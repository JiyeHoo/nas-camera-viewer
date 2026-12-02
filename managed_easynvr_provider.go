package main

import (
	"context"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"
)

const xiaomiProviderPath = "/proc/xiaomi/"

func (v *viewer) registerXiaomiProvider(mux *http.ServeMux) {
	prefix := v.mount + "/xiaomi-provider"
	page := v.static("web/xiaomi.html", "text/html; charset=utf-8")
	mux.HandleFunc("GET "+prefix+"/{$}", func(w http.ResponseWriter, r *http.Request) {
		if v.currentXiaomiSetup().Phase != "ready" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; frame-src 'self'; connect-src 'self'; img-src 'self' data:; base-uri 'none'; frame-ancestors 'self'; form-action 'none'")
		page(w, r)
	})
	mux.HandleFunc("GET "+prefix+"/widget.js", v.static("web/xiaomi.js", "text/javascript; charset=utf-8"))
	mux.HandleFunc("GET "+prefix+"/widget.css", v.static("web/xiaomi.css", "text/css; charset=utf-8"))
	vendorPath := prefix + xiaomiProviderPath + "{resource...}"
	mux.HandleFunc("GET "+vendorPath, v.proxyXiaomiProvider)
	mux.HandleFunc("POST "+vendorPath, sameOrigin(v.proxyXiaomiProvider))
	mux.HandleFunc("DELETE "+vendorPath, sameOrigin(v.proxyXiaomiProvider))
	mux.HandleFunc("POST "+v.mount+"/api/setup/xiaomi/link", sameOrigin(v.linkXiaomiProviderDevice))
}

func xiaomiProviderResource(method, resource string) bool {
	if resource == "api/xiaomi" {
		return method == http.MethodGet || method == http.MethodPost || method == http.MethodDelete
	}
	if resource == "api/xiaomi/icon" {
		return method == http.MethodGet
	}
	if method != http.MethodGet {
		return false
	}
	if resource == "" {
		return true
	}
	if !strings.HasPrefix(resource, "assets/") || path.Clean(resource) != resource {
		return false
	}
	switch path.Ext(resource) {
	case ".js", ".css", ".svg", ".png", ".ico", ".woff2":
		return true
	default:
		return false
	}
}

func (v *viewer) proxyXiaomiProvider(w http.ResponseWriter, r *http.Request) {
	resource := r.PathValue("resource")
	if v.managed == nil || !safePath(r.URL) || !xiaomiProviderResource(r.Method, resource) {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodGet && !secureXiaomiOrigin(r.Header.Get("Origin")) {
		replyError(w, http.StatusForbidden, "请在迅雷 App 的手机入口或已配置 HTTPS 的 NAS 入口完成小米授权。")
		return
	}
	// Use the app's private admin session only on this one vendor component.
	client, token, err := v.managed.adminSession(r.Context())
	if err != nil || v.managed.state().Phase != "ready" {
		replyError(w, http.StatusBadGateway, "接入服务尚未就绪，请返回应用重试。")
		return
	}
	if r.Method != http.MethodGet {
		r.Body = http.MaxBytesReader(w, r.Body, 24<<10)
	}
	proxy := &httputil.ReverseProxy{
		Transport: client.client.Transport,
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(client.base)
			request.Out.URL.Path = xiaomiProviderPath + resource
			request.Out.URL.RawPath = ""
			request.Out.Header.Del("Cookie")
			request.Out.Header.Del("Origin")
			request.Out.Header.Del("Referer")
			request.Out.Header.Set("Authorization", "Bearer "+token)
		},
		ModifyResponse: func(resp *http.Response) error {
			resp.Header.Del("Location")
			resp.Header.Del("Set-Cookie")
			resp.Header.Del("Content-Security-Policy")
			resp.Header.Del("X-Frame-Options")
			resp.Header.Set("Cache-Control", "private, no-store")
			resp.Header.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; connect-src 'self'; img-src 'self' data: blob: https://account.xiaomi.com; font-src 'self'; frame-ancestors 'self'; base-uri 'none'; form-action 'none'")
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			replyError(w, http.StatusBadGateway, "暂时无法打开小米授权服务，请重试。")
		},
	}
	w.Header().Del("Content-Security-Policy")
	proxy.ServeHTTP(w, r)
}

func secureXiaomiOrigin(raw string) bool {
	origin, err := url.Parse(raw)
	if err != nil {
		return false
	}
	if origin.Scheme == "https" && origin.Hostname() != "" {
		return true
	}
	ip, err := netip.ParseAddr(origin.Hostname())
	return origin.Scheme == "http" && (origin.Hostname() == "localhost" || err == nil && ip.Unmap().IsLoopback())
}

func (v *viewer) linkXiaomiProviderDevice(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Name    string `json:"name"`
		PullURL string `json:"pullUrl"`
	}
	if !readJSON(w, r, &request) {
		return
	}
	if v.managed == nil || v.managed.state().Phase != "ready" {
		replyError(w, http.StatusConflict, "请先启动小米摄像头接入服务。")
		return
	}
	source, parseErr := url.Parse(request.PullURL)
	if parseErr != nil || !validXiaomiProviderSource(source) || len(request.PullURL) > 4096 ||
		cameraInputValid(cameraPatch{Name: &request.Name}) != "" {
		replyError(w, http.StatusBadRequest, "未收到有效的小米摄像头资料，请重新选择设备。")
		return
	}
	client, token, err := v.managed.adminSession(r.Context())
	if err != nil {
		replyError(w, http.StatusBadGateway, err.Error())
		return
	}
	v.managed.linkMu.Lock()
	device, err := client.LinkXiaomi(r.Context(), token, request.Name, request.PullURL)
	v.managed.linkMu.Unlock()
	if err != nil {
		replyError(w, http.StatusBadGateway, "暂时无法连接这个摄像头，请确认设备在线后重试。")
		return
	}
	response := map[string]string{"id": device.ID}
	ctx, cancel := context.WithTimeout(r.Context(), 22*time.Second)
	defer cancel()
	if cameraID := v.tryAddLinkedXiaomi(ctx, client, token, device.ID, request.Name); cameraID != "" {
		response["cameraId"] = cameraID
	}
	writeJSON(w, http.StatusOK, response)
}

func (v *viewer) tryAddLinkedXiaomi(ctx context.Context, client *easyNVRClient, token, deviceID, name string) string {
	for attempt := 0; attempt < 4; attempt++ {
		channels, err := client.ListChannels(ctx, token, deviceID)
		if err != nil || len(channels) > 1 {
			return ""
		}
		if len(channels) == 1 && channels[0].DeviceID == deviceID {
			channel := channels[0]
			if !easyNVRResourceID.MatchString(channel.ID) {
				return ""
			}
			item, err := v.buildManagedCamera(ctx, client, token, channel.ID, name)
			if err == nil {
				if _, err := v.saveManagedCameras([]camera{item}); err == nil {
					return item.ID
				}
				return ""
			}
		}
		timer := time.NewTimer(600 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ""
		case <-timer.C:
		}
	}
	return ""
}

func validXiaomiProviderSource(source *url.URL) bool {
	if source == nil || source.Scheme != "xiaomi" || source.Opaque != "" || source.Fragment != "" ||
		source.Path != "" && source.Path != "/" || source.Port() != "" || source.Query().Get("did") == "" {
		return false
	}
	host, err := netip.ParseAddr(source.Hostname())
	return err == nil && host.Zone() == "" && host.Unmap().IsPrivate()
}
