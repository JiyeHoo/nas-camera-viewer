package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	go2RTCXiaomiResponseLimit = 1 << 20
	go2RTCXiaomiChallengeTTL  = 8 * time.Minute
	go2RTCXiaomiDeviceTTL     = 2 * time.Minute
)

var (
	go2RTCOpaqueID    = regexp.MustCompile(`^[a-f0-9]{48}$`)
	go2RTCCameraID    = regexp.MustCompile(`^go2rtc-[a-f0-9]{24}$`)
	go2RTCMiAccount   = regexp.MustCompile(`^[0-9]{1,24}$`)
	go2RTCMiDevice    = regexp.MustCompile(`^[a-zA-Z0-9._:-]{1,128}$`)
	go2RTCMiModel     = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{2,127}$`)
	go2RTCVerifyCode  = regexp.MustCompile(`^[0-9]{4,10}$`)
	go2RTCCaptchaCode = regexp.MustCompile(`^[A-Za-z0-9]{1,12}$`)

	errGo2RTCUnavailable = errors.New("暂时无法连接摄像头接入服务，请稍后重试")
	errGo2RTCAuthInput   = errors.New("请检查小米账号或验证码")
	errGo2RTCAuthBusy    = errors.New("其他页面正在授权小米账号，请在原页面继续，或稍后重试")
	errGo2RTCAuthExpired = errors.New("这次小米账号验证已失效，请重新登录")
	errGo2RTCAuthFailed  = errors.New("小米账号验证未通过，请检查账号或验证码后重试")
	errGo2RTCDevices     = errors.New("暂时无法读取小米摄像头，请核对米家地区，或重新授权")
	errGo2RTCDevice      = errors.New("这台摄像头已不可选，请更新设备列表")
	errGo2RTCProvision   = errors.New("无法添加摄像头，请稍后重试")
)

type go2RTCAuthInput struct {
	Username    string `json:"username"`
	Password    string `json:"password"`
	Captcha     string `json:"captcha"`
	Verify      string `json:"verify"`
	ChallengeID string `json:"challengeId"`
	Region      string `json:"region"`
}

type go2RTCAuthResult struct {
	Phase       string `json:"phase"`
	ChallengeID string `json:"challengeId,omitempty"`
	Captcha     string `json:"captcha,omitempty"`
	CaptchaType string `json:"captchaType,omitempty"`
	MaskedPhone string `json:"maskedPhone,omitempty"`
	MaskedEmail string `json:"maskedEmail,omitempty"`
}

type go2RTCXiaomiDevice struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Model string `json:"model"`
}

type go2RTCXiaomiProfile uint8

const (
	go2RTCXiaomiDefault go2RTCXiaomiProfile = iota
	go2RTCXiaomiPTZ3TCP
	go2RTCXiaomiPTZ3VideoOnly
	go2RTCXiaomiPTZ3AutoQuality
)

const go2RTCXiaomiPTZ3Model = "chuangmi.camera.069a01"

type go2RTCAuthorizedSource struct {
	model string
	url   string
}

type go2RTCChallenge struct {
	id      string
	owner   string
	phase   string
	region  string
	expires time.Time
}

type go2RTCXiaomi struct {
	base       *url.URL
	client     *http.Client
	addAuth    func(*http.Request) bool
	regionFile string

	// The provider owns exactly one in-memory login flow and writes credentials
	// and stream registrations to the same configuration file.
	mu           sync.Mutex
	challenge    go2RTCChallenge
	region       string
	sources      map[string]go2RTCAuthorizedSource
	devices      []go2RTCXiaomiDevice
	sourcesUntil time.Time
}

func newGo2RTCXiaomi(baseURL string, auth func(*http.Request) bool, regionFile ...string) *go2RTCXiaomi {
	c := &go2RTCXiaomi{region: "cn", addAuth: auth, client: &http.Client{
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 4 * time.Second}).DialContext,
			MaxConnsPerHost:       4,
			IdleConnTimeout:       20 * time.Second,
			ResponseHeaderTimeout: 95 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	if len(regionFile) > 0 {
		c.regionFile = regionFile[0]
		if _, err := os.Lstat(c.regionFile); err == nil {
			var region string
			if raw, err := readPrivateDocument(c.regionFile); err == nil &&
				decodeDocument(raw, &region) == nil && validGo2RTCRegion(region) {
				c.region = region
			}
		}
	}
	base, err := url.Parse(baseURL)
	if err == nil && base.Scheme == "http" && base.User == nil && base.Opaque == "" &&
		(base.Path == "" || base.Path == "/") && base.RawQuery == "" && !base.ForceQuery && base.Fragment == "" {
		host, err := netip.ParseAddr(base.Hostname())
		if err == nil && host.IsLoopback() && base.Port() != "" {
			c.base = base
		}
	}
	return c
}

func validGo2RTCRegion(region string) bool {
	switch region {
	case "cn", "de", "i2", "in", "ru", "sg", "tw", "us":
		return true
	}
	return false
}

func (c *go2RTCXiaomi) authorize(ctx context.Context, owner string, input go2RTCAuthInput) (go2RTCAuthResult, error) {
	if !go2RTCOpaqueID.MatchString(owner) {
		return go2RTCAuthResult{}, errGo2RTCAuthExpired
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return go2RTCAuthResult{}, err
	}
	if time.Now().After(c.challenge.expires) {
		c.challenge = go2RTCChallenge{}
	}
	if c.challenge.owner != "" && subtle.ConstantTimeCompare([]byte(c.challenge.owner), []byte(owner)) != 1 {
		return go2RTCAuthResult{}, errGo2RTCAuthBusy
	}
	form, region, err := c.authorizationForm(input)
	if err != nil {
		return go2RTCAuthResult{}, err
	}

	// go2rtc's Xiaomi API handles the challenge independently of the browser
	// connection. Wait for its response before allowing another auth request.
	upstream, cancel := context.WithTimeout(context.WithoutCancel(ctx), 95*time.Second)
	defer cancel()
	status, raw, err := c.request(upstream, http.MethodPost, "/api/xiaomi", nil, form)
	if err != nil {
		c.challenge = go2RTCChallenge{owner: owner, expires: time.Now().Add(20 * time.Second)}
		return go2RTCAuthResult{}, err
	}
	switch status {
	case http.StatusOK, http.StatusNoContent:
		c.challenge = go2RTCChallenge{}
		c.region = region
		c.sources = nil
		c.devices = nil
		if c.regionFile != "" {
			if err := writePrivateDocument(c.regionFile, region, false); err != nil {
				return go2RTCAuthResult{}, errors.New("小米账号已验证，但 NAS 暂时无法保存米家地区")
			}
		}
		return go2RTCAuthResult{Phase: "authorized"}, nil
	case http.StatusUnauthorized:
		result, err := parseGo2RTCChallenge(raw)
		if err != nil {
			c.challenge = go2RTCChallenge{}
			return go2RTCAuthResult{}, err
		}
		var id [24]byte
		if _, err := rand.Read(id[:]); err != nil {
			c.challenge = go2RTCChallenge{}
			return go2RTCAuthResult{}, errGo2RTCUnavailable
		}
		result.ChallengeID = hex.EncodeToString(id[:])
		c.challenge = go2RTCChallenge{
			id: result.ChallengeID, owner: owner, phase: result.Phase, region: region,
			expires: time.Now().Add(go2RTCXiaomiChallengeTTL),
		}
		return result, nil
	default:
		return go2RTCAuthResult{}, errGo2RTCAuthFailed
	}
}

func (c *go2RTCXiaomi) authorizationForm(input go2RTCAuthInput) (url.Values, string, error) {
	username := strings.TrimSpace(input.Username)
	captcha, verify := strings.TrimSpace(input.Captcha), strings.TrimSpace(input.Verify)
	if input.ChallengeID == "" {
		region := input.Region
		if region == "" {
			region = c.region
		}
		if username == "" || len(username) > 160 || input.Password == "" || len(input.Password) > 256 ||
			strings.ContainsFunc(username, unicode.IsControl) || strings.ContainsFunc(input.Password, unicode.IsControl) ||
			captcha != "" || verify != "" || !validGo2RTCRegion(region) {
			return nil, "", errGo2RTCAuthInput
		}
		return url.Values{"username": {username}, "password": {input.Password}}, region, nil
	}
	if !go2RTCOpaqueID.MatchString(input.ChallengeID) ||
		subtle.ConstantTimeCompare([]byte(c.challenge.id), []byte(input.ChallengeID)) != 1 {
		return nil, "", errGo2RTCAuthExpired
	}
	if username != "" || input.Password != "" || input.Region != "" {
		return nil, "", errGo2RTCAuthInput
	}
	if c.challenge.phase == "captcha" && go2RTCCaptchaCode.MatchString(captcha) && verify == "" {
		return url.Values{"captcha": {captcha}}, c.challenge.region, nil
	}
	if c.challenge.phase == "verify" && go2RTCVerifyCode.MatchString(verify) && captcha == "" {
		return url.Values{"verify": {verify}}, c.challenge.region, nil
	}
	return nil, "", errGo2RTCAuthInput
}

func parseGo2RTCChallenge(raw []byte) (go2RTCAuthResult, error) {
	var response struct {
		Captcha     []byte `json:"captcha"`
		VerifyPhone string `json:"verify_phone"`
		VerifyEmail string `json:"verify_email"`
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return go2RTCAuthResult{}, errGo2RTCAuthFailed
	}
	if len(response.Captcha) > 0 {
		format := http.DetectContentType(response.Captcha)
		if len(response.Captcha) > 256<<10 || (format != "image/jpeg" && format != "image/png" && format != "image/gif") {
			return go2RTCAuthResult{}, errGo2RTCAuthFailed
		}
		return go2RTCAuthResult{Phase: "captcha", Captcha: base64.StdEncoding.EncodeToString(response.Captcha), CaptchaType: format}, nil
	}
	if response.VerifyEmail != "" || response.VerifyPhone != "" {
		// A vendor hint must be masked before inclusion in a public response.
		return go2RTCAuthResult{Phase: "verify", MaskedPhone: maskedGo2RTCHint(response.VerifyPhone),
			MaskedEmail: maskedGo2RTCHint(response.VerifyEmail)}, nil
	}
	return go2RTCAuthResult{}, errGo2RTCAuthFailed
}

func maskedGo2RTCHint(raw string) string {
	if len(raw) <= 100 && strings.ContainsAny(raw, "*•") && !strings.ContainsFunc(raw, unicode.IsControl) {
		return raw
	}
	return ""
}

func (c *go2RTCXiaomi) list(ctx context.Context) ([]go2RTCXiaomiDevice, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.refreshDevices(ctx)
}

func (c *go2RTCXiaomi) discovered(ctx context.Context) ([]go2RTCXiaomiDevice, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sources != nil && time.Now().Before(c.sourcesUntil) {
		return slices.Clone(c.devices), nil
	}
	return c.refreshDevices(ctx)
}

// Caller holds mu so the device metadata and private sources are one snapshot.
func (c *go2RTCXiaomi) refreshDevices(ctx context.Context) ([]go2RTCXiaomiDevice, error) {
	c.sources = nil
	c.devices = nil
	listCtx, cancel := context.WithTimeout(ctx, 24*time.Second)
	defer cancel()
	status, raw, err := c.request(listCtx, http.MethodGet, "/api/xiaomi", nil, nil)
	if err != nil || status != http.StatusOK {
		return nil, errGo2RTCDevices
	}
	var accounts []string
	if json.Unmarshal(raw, &accounts) != nil || len(accounts) > 12 {
		return nil, errGo2RTCDevices
	}
	sources := make(map[string]go2RTCAuthorizedSource)
	items := []go2RTCXiaomiDevice{}
	for _, account := range accounts {
		if !go2RTCMiAccount.MatchString(account) {
			continue
		}
		query := url.Values{"id": {account}, "region": {c.region}}
		status, raw, err := c.request(listCtx, http.MethodGet, "/api/xiaomi", query, nil)
		if err != nil {
			return nil, errGo2RTCDevices
		}
		if status == http.StatusNotFound {
			continue
		}
		var body struct {
			Sources []struct {
				Name string `json:"name"`
				URL  string `json:"url"`
			} `json:"sources"`
		}
		if status != http.StatusOK || json.Unmarshal(raw, &body) != nil || len(body.Sources) > 256 {
			return nil, errGo2RTCDevices
		}
		for _, candidate := range body.Sources {
			item, source, ok := go2RTCMiHomeDevice(account, c.region, candidate.Name, candidate.URL)
			if _, seen := sources[item.ID]; !ok || seen {
				continue
			}
			items = append(items, item)
			sources[item.ID] = go2RTCAuthorizedSource{model: item.Model, url: source}
		}
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Name == items[j].Name {
			return items[i].ID < items[j].ID
		}
		return items[i].Name < items[j].Name
	})
	c.sources, c.devices = sources, slices.Clone(items)
	c.sourcesUntil = time.Now().Add(go2RTCXiaomiDeviceTTL)
	return items, nil
}

func go2RTCMiHomeDevice(account, region, name, raw string) (go2RTCXiaomiDevice, string, bool) {
	if len(raw) > 1024 || strings.ContainsFunc(raw, unicode.IsControl) {
		return go2RTCXiaomiDevice{}, "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "xiaomi" || u.User == nil || u.Opaque != "" || u.Fragment != "" ||
		u.Path != "" || u.Port() != "" || u.User.Username() != account {
		return go2RTCXiaomiDevice{}, "", false
	}
	if userRegion, ok := u.User.Password(); !ok || userRegion != region {
		return go2RTCXiaomiDevice{}, "", false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || ip.Zone() != "" || !ip.Unmap().IsPrivate() {
		return go2RTCXiaomiDevice{}, "", false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil || len(query) != 2 || len(query["did"]) != 1 || len(query["model"]) != 1 {
		return go2RTCXiaomiDevice{}, "", false
	}
	did, model := query.Get("did"), query.Get("model")
	if !go2RTCMiDevice.MatchString(did) || !go2RTCMiModel.MatchString(model) {
		return go2RTCXiaomiDevice{}, "", false
	}
	fingerprint := sha256.Sum256([]byte(account + "\x00" + region + "\x00" + did))
	id := "go2rtc-" + hex.EncodeToString(fingerprint[:12])
	name = strings.TrimSpace(name)
	if name == "" || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 80 || strings.ContainsFunc(name, unicode.IsControl) {
		name = "小米摄像头"
	}
	// Canonicalize the only validated provider fields rather than passing a
	// browser-selected or unchecked producer URL to the vendor's write API.
	u.RawQuery = query.Encode()
	return go2RTCXiaomiDevice{ID: id, Name: name, Model: model}, u.String(), true
}

func (c *go2RTCXiaomi) attach(ctx context.Context, deviceID, streamName string) error {
	return c.attachWithProfile(ctx, deviceID, streamName, go2RTCXiaomiDefault)
}

func (c *go2RTCXiaomi) attachWithProfile(ctx context.Context, deviceID, streamName string, profile go2RTCXiaomiProfile) error {
	if !go2RTCCameraID.MatchString(deviceID) || streamName != deviceID {
		return errGo2RTCDevice
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	source, found := c.sources[deviceID]
	if !found || !time.Now().Before(c.sourcesUntil) {
		return errGo2RTCDevice
	}
	address, err := source.address(profile)
	if err != nil {
		return err
	}
	attachCtx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	query := url.Values{"name": {streamName}, "src": {address}}
	status, _, err := c.request(attachCtx, http.MethodPut, "/api/streams", query, nil)
	if err != nil || status != http.StatusOK {
		return errGo2RTCProvision
	}
	return nil
}

func (s go2RTCAuthorizedSource) address(profile go2RTCXiaomiProfile) (string, error) {
	if profile == go2RTCXiaomiDefault {
		return s.url, nil
	}
	if s.model != go2RTCXiaomiPTZ3Model || profile > go2RTCXiaomiPTZ3AutoQuality {
		return "", errGo2RTCDevice
	}
	upstream, err := url.Parse(s.url)
	if err != nil {
		return "", errGo2RTCDevice
	}
	query := upstream.Query()
	query.Set("transport", "tcp")
	if profile >= go2RTCXiaomiPTZ3VideoOnly {
		query.Set("audio", "0")
	}
	if profile == go2RTCXiaomiPTZ3AutoQuality {
		query.Set("subtype", "0")
	}
	upstream.RawQuery = query.Encode()
	return upstream.String(), nil
}

func (c *go2RTCXiaomi) request(ctx context.Context, method, path string, query, form url.Values) (int, []byte, error) {
	if c.base == nil || c.addAuth == nil {
		return 0, nil, errGo2RTCUnavailable
	}
	endpoint := *c.base
	endpoint.Path = path
	endpoint.RawQuery = query.Encode()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil || !c.addAuth(req) {
		return 0, nil, errGo2RTCUnavailable
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return 0, nil, errGo2RTCUnavailable
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, go2RTCXiaomiResponseLimit+1))
	if err != nil || len(raw) > go2RTCXiaomiResponseLimit {
		return 0, nil, errGo2RTCUnavailable
	}
	return resp.StatusCode, bytes.TrimSpace(raw), nil
}
