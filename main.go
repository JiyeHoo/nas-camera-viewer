package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

//go:embed web/* LICENSE.hls.js LICENSE.Apache-2.0
var assets embed.FS

const configLimit = 64 << 10

var (
	mountPattern = regexp.MustCompile(`^(?:/[A-Za-z0-9_-]+)*$`)
	cameraID     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
)

type camera struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	HLSURL string `json:"hlsUrl"`
}

type viewer struct {
	configPath string
	mount      string
	sealer     cipher.AEAD
	client     *http.Client
}

func main() {
	host := flag.String("host", "127.0.0.1", "loopback address")
	port := flag.Int("port", 3093, "HTTP port")
	mount := flag.String("mount", "", "Relay mount path")
	settings := flag.String("config", "cameras.json", "camera configuration file")
	flag.Parse()

	addr, err := netip.ParseAddr(*host)
	if err != nil || !addr.IsLoopback() || *port < 1 || *port > 65535 || !mountPattern.MatchString(*mount) {
		log.Fatal("invalid loopback address, port, or mount path")
	}
	configPath, err := filepath.Abs(*settings)
	if err != nil {
		log.Fatal(err)
	}
	if err := ensureConfig(configPath); err != nil {
		log.Fatal(err)
	}
	viewer, err := newViewer(configPath, *mount)
	if err != nil {
		log.Fatal(err)
	}
	server := &http.Server{
		Addr:              net.JoinHostPort(*host, strconv.Itoa(*port)),
		Handler:           viewer.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
		WriteTimeout:      45 * time.Second,
	}
	log.Printf("camera viewer listening on %s%s/", server.Addr, *mount)
	log.Fatal(server.ListenAndServe())
}

func newViewer(configPath, mount string) (*viewer, error) {
	key := make([]byte, 32)
	rand.Read(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	sealer, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 4 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		DisableCompression:    true,
		MaxIdleConns:          24,
		MaxIdleConnsPerHost:   8,
		MaxConnsPerHost:       16,
		IdleConnTimeout:       45 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 12 * time.Second,
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return &viewer{configPath: configPath, mount: mount, sealer: sealer, client: client}, nil
}

func ensureConfig(path string) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	_, writeErr := io.WriteString(file, "[]\n")
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		os.Remove(path)
		return err
	}
	return nil
}

func readCameras(path string) ([]camera, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("配置文件无法读取")
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.New("配置文件无法读取")
	}
	defer file.Close()
	raw, err := io.ReadAll(io.LimitReader(file, configLimit+1))
	if err != nil || len(raw) > configLimit {
		return nil, errors.New("配置文件读取失败或超过 64 KB")
	}

	cameras := []camera{}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&cameras); err != nil || cameras == nil || decoder.Decode(new(any)) != io.EOF {
		return nil, errors.New("配置需要是包含 id、name 和 hlsUrl 的 JSON 数组")
	}
	if len(cameras) > 24 {
		return nil, errors.New("最多配置 24 路摄像头")
	}
	ids := make(map[string]bool)
	for index, camera := range cameras {
		_, err := parseHLSURL(camera.HLSURL)
		if err != nil || !cameraID.MatchString(camera.ID) || ids[camera.ID] ||
			strings.TrimSpace(camera.Name) == "" || utf8.RuneCountInString(camera.Name) > 80 {
			return nil, fmt.Errorf("第 %d 路配置无效，请检查唯一 id、名称和局域网 HLS 地址", index+1)
		}
		ids[camera.ID] = true
	}
	return cameras, nil
}

func parseHLSURL(raw string) (*url.URL, error) {
	parsed, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || parsed == nil || !isPrivateHTTP(parsed) ||
		!strings.HasSuffix(strings.ToLower(parsed.Path), ".m3u8") || !safePath(parsed) {
		return nil, errors.New("invalid HLS address")
	}
	return parsed, nil
}

func isPrivateHTTP(parsed *url.URL) bool {
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Opaque != "" ||
		parsed.User != nil || parsed.Fragment != "" {
		return false
	}
	address, err := netip.ParseAddr(parsed.Hostname())
	if err != nil || address.Zone() != "" {
		return false
	}
	port := parsed.Port()
	if port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return false
		}
	}
	address = address.Unmap()
	return address.IsPrivate() || address.IsLoopback()
}

func (v *viewer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+v.mount+"/{$}", v.static("web/index.html", "text/html; charset=utf-8"))
	mux.HandleFunc("GET "+v.mount+"/health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET "+v.mount+"/assets/styles.css", v.static("web/styles.css", "text/css; charset=utf-8"))
	mux.HandleFunc("GET "+v.mount+"/assets/app.js", v.static("web/app.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET "+v.mount+"/assets/hls.min.js", v.static("web/hls.min.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET "+v.mount+"/assets/hls-license.txt", v.static("LICENSE.hls.js", "text/plain; charset=utf-8"))
	mux.HandleFunc("GET "+v.mount+"/assets/apache-2.0.txt", v.static("LICENSE.Apache-2.0", "text/plain; charset=utf-8"))
	mux.HandleFunc("GET "+v.mount+"/api/cameras", v.listCameras)
	mux.HandleFunc("GET "+v.mount+"/streams/{id}/{reference}", v.stream)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self'; media-src 'self' blob:; base-uri 'none'; frame-ancestors 'self'; form-action 'none'")
		mux.ServeHTTP(w, r)
	})
}

func (v *viewer) static(filename, contentType string) http.HandlerFunc {
	content, err := assets.ReadFile(filename)
	if err != nil {
		log.Fatal(err)
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		http.ServeContent(w, r, filename, time.Time{}, bytes.NewReader(content))
	}
}

func (v *viewer) listCameras(w http.ResponseWriter, _ *http.Request) {
	type entry struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	response := struct {
		Cameras   []entry `json:"cameras"`
		SetupFile string  `json:"setupFile"`
		Error     string  `json:"error,omitempty"`
	}{Cameras: []entry{}, SetupFile: v.configPath}

	cameras, err := readCameras(v.configPath)
	if err != nil {
		response.Error = err.Error()
	}
	for _, camera := range cameras {
		response.Cameras = append(response.Cameras, entry{ID: camera.ID, Name: camera.Name})
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(response)
}
