package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"embed"
	"errors"
	"flag"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed web/* LICENSE.hls.js LICENSE.Apache-2.0
var assets embed.FS

var mountPattern = regexp.MustCompile(`^(?:/[A-Za-z0-9_-]+)*$`)

type viewer struct {
	configPath         string
	mount              string
	sealer             cipher.AEAD
	client             *http.Client
	go2rtcMasterClient *http.Client
	app                *application
	managed            *managedEasyNVR
	go2rtc             *managedGo2RTC
	go2rtcLive         go2rtcLiveCache
	go2rtcSetup        go2rtcSetupClient
}

func main() {
	host := flag.String("host", "127.0.0.1", "loopback address")
	port := flag.Int("port", 3093, "HTTP port")
	mount := flag.String("mount", "", "Relay mount path")
	config := flag.String("config", "", "camera configuration file")
	home := flag.String("home", "", "private application configuration directory")
	recordingsDir := flag.String("recordings-dir", "", "default recording workspace")
	allowedRoots := flag.String("allowed-roots", "", "comma-separated authorized storage roots")
	managedEasyNVR := flag.Bool("managed-easynvr", true, "offer automatic EasyNVR hosting for Xiaomi onboarding")
	managedGo2RTC := flag.Bool("managed-go2rtc", true, "enable the native Xiaomi connection service")
	flag.Parse()

	addr, err := netip.ParseAddr(*host)
	if err != nil || !addr.IsLoopback() || *port < 1 || *port > 65535 || !mountPattern.MatchString(*mount) {
		log.Fatal("invalid loopback address, port, or mount path")
	}
	configPath := *config
	if configPath == "" {
		configPath = filepath.Join(*home, "cameras.json")
	}
	configPath, err = filepath.Abs(configPath)
	if err != nil {
		log.Fatal(err)
	}
	homePath := *home
	if homePath == "" {
		homePath = filepath.Dir(configPath)
	}
	homePath, err = filepath.Abs(homePath)
	if err != nil {
		log.Fatal(err)
	}
	viewer, err := newViewer(configPath, *mount)
	if err != nil {
		log.Fatal(err)
	}
	if err := viewer.configure(homePath, *recordingsDir, *allowedRoots); err != nil {
		log.Fatal(err)
	}
	if *managedEasyNVR {
		viewer.managed = newManagedEasyNVR(homePath, *mount)
	}
	if *managedGo2RTC {
		viewer.go2rtc = newManagedGo2RTC(homePath, *mount)
		viewer.go2rtcSetup.regionFile = filepath.Join(homePath, "go2rtc-region.json")
	}
	server := &http.Server{
		Addr:              net.JoinHostPort(*host, strconv.Itoa(*port)),
		Handler:           viewer.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		IdleTimeout:       30 * time.Second,
		WriteTimeout:      45 * time.Second,
	}
	if err := viewer.serve(server); err != nil {
		log.Fatal(err)
	}
}

func (v *viewer) serve(server *http.Server) error {
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	lifetime, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	v.app.syncCameras()
	go v.app.follow(lifetime)
	if v.managed != nil {
		v.managed.restore(lifetime)
	}
	if v.go2rtc != nil {
		v.go2rtc.restore(lifetime)
	}
	exit := make(chan error, 1)
	go func() { exit <- server.Serve(listener) }()
	log.Printf("camera viewer listening on %s%s/", listener.Addr(), v.mount)

	select {
	case err = <-exit:
	case <-lifetime.Done():
	}
	stop()
	deadline, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	shutdown := make(chan error, 1)
	go func() { shutdown <- server.Shutdown(deadline) }()
	if failure := v.app.recorder.Close(deadline); failure != nil {
		log.Print("录像收口超过停止等待时间")
	}
	if failure := <-shutdown; failure != nil {
		server.Close()
	}
	if v.managed != nil {
		v.managed.wait(deadline)
	}
	if v.go2rtc != nil {
		v.go2rtc.wait(deadline)
	}
	v.client.CloseIdleConnections()
	if v.go2rtcMasterClient != nil {
		v.go2rtcMasterClient.CloseIdleConnections()
	}
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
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
	go2rtcTransport := transport.Clone()
	go2rtcTransport.ResponseHeaderTimeout = 35 * time.Second
	go2rtcMasterClient := &http.Client{
		Transport: go2rtcTransport, Timeout: 40 * time.Second, CheckRedirect: client.CheckRedirect,
	}
	return &viewer{configPath: configPath, mount: mount, sealer: sealer, client: client, go2rtcMasterClient: go2rtcMasterClient}, nil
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
	mux.HandleFunc("GET "+v.mount+"/assets/qrcodegen.js", v.static("web/qrcodegen.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET "+v.mount+"/assets/hls-license.txt", v.static("LICENSE.hls.js", "text/plain; charset=utf-8"))
	mux.HandleFunc("GET "+v.mount+"/assets/apache-2.0.txt", v.static("LICENSE.Apache-2.0", "text/plain; charset=utf-8"))
	mux.HandleFunc("GET "+v.mount+"/api/cameras", v.listCameras)
	mux.HandleFunc("GET "+v.mount+"/streams/{id}/{reference}", v.stream)
	if v.app != nil {
		v.registerAPI(mux)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' blob: data:; media-src 'self' blob:; base-uri 'none'; frame-ancestors 'self'; form-action 'none'")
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
