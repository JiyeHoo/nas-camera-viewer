package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

const (
	easyNVRResponseLimit = 2 << 20
	// Matches the "永久" duration used by the EasyNVR 7.7.423 share dialog.
	easyNVRLongShareSeconds = 999999999
)

var (
	errEasyNVRUnavailable = errors.New("无法连接本机 EasyNVR，请检查服务是否已经启动")
	errEasyNVRAuth        = errors.New("EasyNVR 登录失效或凭据不正确")
	errEasyNVRResponse    = errors.New("EasyNVR 返回了无法识别的数据")
	errEasyNVRCaptcha     = errors.New("EasyNVR 管理账号要求验证码，请先在 EasyNVR 管理页面完成验证")
	errEasyNVRHLS         = errors.New("这路摄像头尚未提供可读取的 HLS 地址，请检查 EasyNVR 的分发设置和通道状态")
	easyNVRResourceID     = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

// easyNVRClient is for the locally managed EasyNVR instance. Its control API
// never follows redirects or sends the vendor bearer to another service.
type easyNVRClient struct {
	base   *url.URL
	client *http.Client
	linkMu sync.Mutex
}

type easyNVRLogin struct {
	Token         string
	UserID        string
	RequiresReset bool
	Timeout       time.Duration
}

type easyNVRDevice struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Protocol  string `json:"protocol"`
	Available *bool  `json:"status,omitempty"`
	source    string
}

func (d *easyNVRDevice) UnmarshalJSON(raw []byte) error {
	type fields easyNVRDevice
	var decoded struct {
		fields
		Source string `json:"url"`
	}
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return err
	}
	*d = easyNVRDevice(decoded.fields)
	d.source = decoded.Source
	return nil
}

type easyNVRChannel struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	DeviceID  string `json:"device_id"`
	Protocol  string `json:"protocol"`
	Available *bool  `json:"status,omitempty"`
}

func newEasyNVRClient(baseURL string) (*easyNVRClient, error) {
	base, err := url.Parse(baseURL)
	if err != nil || base.Scheme != "http" || base.User != nil || base.RawQuery != "" || base.ForceQuery || base.Fragment != "" {
		return nil, errEasyNVRUnavailable
	}
	address, err := netip.ParseAddr(base.Hostname())
	if err != nil || !address.IsLoopback() || !safePath(base) && base.Path != "" {
		return nil, errEasyNVRUnavailable
	}
	base.Path = strings.TrimRight(base.Path, "/") + "/"
	return &easyNVRClient{base: base, client: &http.Client{
		Timeout:       12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			DialContext: (&net.Dialer{Timeout: 4 * time.Second}).DialContext,
		},
	}}, nil
}

func (c *easyNVRClient) Login(ctx context.Context, username, password string) (easyNVRLogin, error) {
	var captcha struct {
		ID int64 `json:"captcha_id"`
	}
	if err := c.request(ctx, http.MethodPost, "captcha", "", map[string]string{"username": ""}, &captcha); err != nil {
		return easyNVRLogin{}, err
	}
	if captcha.ID != 0 {
		return easyNVRLogin{}, errEasyNVRCaptcha
	}
	var login struct {
		Token         string `json:"token"`
		RequiresReset bool   `json:"is_reset_account"`
		Timeout       int64  `json:"timeout_s"`
		User          struct {
			ID json.Number `json:"id"`
		} `json:"user"`
	}
	body := struct {
		Username  string `json:"username"`
		Password  string `json:"password"`
		CaptchaID int64  `json:"captcha_id"`
		Captcha   string `json:"captcha"`
	}{Username: username, Password: easyNVRPassword(password)}
	if err := c.request(ctx, http.MethodPost, "login", "", body, &login); err != nil {
		return easyNVRLogin{}, err
	}
	userID := login.User.ID.String()
	if !validEasyNVRToken(login.Token) || !easyNVRResourceID.MatchString(userID) || login.Timeout < 0 || login.Timeout > 365*24*60*60 {
		return easyNVRLogin{}, errEasyNVRResponse
	}
	return easyNVRLogin{Token: login.Token, UserID: userID, RequiresReset: login.RequiresReset, Timeout: time.Duration(login.Timeout) * time.Second}, nil
}

func (c *easyNVRClient) ResetAccount(ctx context.Context, login easyNVRLogin, username, password string) error {
	if !login.RequiresReset || !easyNVRResourceID.MatchString(login.UserID) || !validEasyNVRToken(login.Token) {
		return errEasyNVRAuth
	}
	body := map[string]string{"username": username, "password": easyNVRPassword(password)}
	return c.request(ctx, http.MethodPut, "users/"+login.UserID+"/reset-account", login.Token, body, nil)
}

func (c *easyNVRClient) ListDevices(ctx context.Context, token string) ([]easyNVRDevice, error) {
	return easyNVRList[easyNVRDevice](ctx, c, "devices", token, nil)
}

func (c *easyNVRClient) ListChannels(ctx context.Context, token, deviceID string) ([]easyNVRChannel, error) {
	filter := url.Values{}
	if deviceID != "" {
		if !easyNVRResourceID.MatchString(deviceID) {
			return nil, errEasyNVRResponse
		}
		filter.Set("device_id", deviceID)
	}
	return easyNVRList[easyNVRChannel](ctx, c, "channels", token, filter)
}

func easyNVRList[T any](ctx context.Context, c *easyNVRClient, path, token string, filter url.Values) ([]T, error) {
	if !validEasyNVRToken(token) {
		return nil, errEasyNVRAuth
	}
	if filter == nil {
		filter = url.Values{}
	}
	filter.Set("size", "50")
	items := []T{}
	for page := 1; page <= 10; page++ {
		var batch struct {
			Items []T `json:"items"`
			Total int `json:"total"`
		}
		filter.Set("page", strconv.Itoa(page))
		if err := c.request(ctx, http.MethodGet, path+"?"+filter.Encode(), token, nil, &batch); err != nil {
			return nil, err
		}
		items = append(items, batch.Items...)
		if len(batch.Items) == 0 || len(items) >= batch.Total {
			break
		}
	}
	return items, nil
}

// LinkXiaomi accepts a device-source value from the authenticated vendor setup
// component. Source addresses stay server-side and are not returned in results.
func (c *easyNVRClient) LinkXiaomi(ctx context.Context, token, name, pullURL string) (easyNVRDevice, error) {
	if !validEasyNVRToken(token) {
		return easyNVRDevice{}, errEasyNVRAuth
	}
	source, err := url.Parse(pullURL)
	if err != nil || source.Scheme != "xiaomi" || source.Host == "" || source.Fragment != "" ||
		len(pullURL) > 4096 || strings.ContainsFunc(pullURL, unicode.IsControl) || strings.TrimSpace(name) == "" || len(name) > 240 || strings.ContainsFunc(name, unicode.IsControl) {
		return easyNVRDevice{}, errors.New("小米摄像头信息无效，请在设备管理页面重新选择")
	}
	c.linkMu.Lock()
	defer c.linkMu.Unlock()
	devices, err := c.ListDevices(ctx, token)
	if err != nil {
		return easyNVRDevice{}, err
	}
	for _, device := range devices {
		if strings.EqualFold(device.Protocol, "xiaomi") && easyNVRResourceID.MatchString(device.ID) && pullURL == device.source {
			return device, nil
		}
	}
	body := map[string]string{"protocol": "XIAOMI", "name": strings.TrimSpace(name), "url": pullURL, "routes": ""}
	var added struct {
		Device easyNVRDevice `json:"device"`
	}
	if err := c.request(ctx, http.MethodPost, "devices", token, body, &added); err != nil {
		return easyNVRDevice{}, err
	}
	if !easyNVRResourceID.MatchString(added.Device.ID) {
		return easyNVRDevice{}, errEasyNVRResponse
	}
	return added.Device, nil
}

func (c *easyNVRClient) ShareHLS(ctx context.Context, token, channelID string) (string, error) {
	if !validEasyNVRToken(token) {
		return "", errEasyNVRAuth
	}
	if !easyNVRResourceID.MatchString(channelID) {
		return "", errEasyNVRResponse
	}
	var shared struct {
		Address struct {
			HLS string `json:"hls"`
		} `json:"address"`
	}
	path := "channels/" + channelID + "/share?active_second=" + strconv.Itoa(easyNVRLongShareSeconds)
	if err := c.request(ctx, http.MethodGet, path, token, nil, &shared); err != nil {
		return "", err
	}
	if shared.Address.HLS == "" {
		return "", errEasyNVRHLS
	}
	stream, err := c.base.Parse(shared.Address.HLS)
	if err != nil || stream.Scheme != c.base.Scheme || stream.Host != c.base.Host {
		return "", errEasyNVRHLS
	}
	if _, err := parseHLSURL(stream.String()); err != nil {
		return "", errEasyNVRHLS
	}
	return stream.String(), nil
}

func (c *easyNVRClient) StartHLS(ctx context.Context, token, channelID string) error {
	if !validEasyNVRToken(token) {
		return errEasyNVRAuth
	}
	if !easyNVRResourceID.MatchString(channelID) {
		return errEasyNVRResponse
	}
	body := map[string]int{"active_second": 60}
	return c.request(ctx, http.MethodPost, "channels/"+channelID+"/play", token, body, nil)
}

func easyNVRPassword(password string) string {
	sum := sha256.Sum256([]byte(password))
	return hex.EncodeToString(sum[:])
}

func validEasyNVRToken(token string) bool {
	return token != "" && len(token) <= 4096 && !strings.ContainsFunc(token, func(r rune) bool {
		return r <= 32 || r >= 127
	})
}

func (c *easyNVRClient) request(ctx context.Context, method, route, token string, payload, response any) error {
	endpoint, err := c.base.Parse(route)
	if err != nil || endpoint.Host != c.base.Host || !strings.HasPrefix(endpoint.Path, c.base.Path) {
		return errEasyNVRResponse
	}
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return errEasyNVRResponse
		}
		body = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, endpoint.String(), body)
	if err != nil {
		return errEasyNVRUnavailable
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	request.Header.Set("Accept", "application/json")
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	result, err := c.client.Do(request)
	if err != nil {
		return errEasyNVRUnavailable
	}
	defer result.Body.Close()
	if result.StatusCode == http.StatusUnauthorized || result.StatusCode == http.StatusForbidden {
		return errEasyNVRAuth
	}
	if result.StatusCode < 200 || result.StatusCode >= 300 {
		return fmt.Errorf("EasyNVR 请求未成功（HTTP %d）", result.StatusCode)
	}
	if response == nil {
		return nil
	}
	raw, err := io.ReadAll(io.LimitReader(result.Body, easyNVRResponseLimit+1))
	if err != nil || len(raw) > easyNVRResponseLimit {
		return errEasyNVRResponse
	}
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return errEasyNVRResponse
	}
	if len(envelope.Data) != 0 {
		raw = envelope.Data
	}
	if err := json.Unmarshal(raw, response); err != nil {
		return errEasyNVRResponse
	}
	return nil
}
