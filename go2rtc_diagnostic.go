package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type go2rtcImportIssue struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

var (
	xiaomiRegisterFailure = go2rtcImportIssue{"xiaomi_register_failed", "设备已在米家列表中，但 NAS 未能注册这路摄像头。请刷新设备列表后重试。"}
	xiaomiServiceFailure  = go2rtcImportIssue{"xiaomi_service_unavailable", "NAS 无法访问本机接入服务。请回到「连接小米摄像头」检查服务状态。"}
	xiaomiCloudFailure    = go2rtcImportIssue{"xiaomi_cloud_key_failed", "NAS 未能从小米服务取得取流密钥。请确认 NAS 能访问小米服务。"}
	xiaomiAuthFailure     = go2rtcImportIssue{"xiaomi_stream_auth_failed", "小米拒绝了这路摄像头的取流授权。请用绑定摄像头的米家账号重新授权。"}
	xiaomiNetworkFailure  = go2rtcImportIssue{"xiaomi_camera_connection_failed", "NAS 应用未能与摄像头建立连接。同一 Wi-Fi 下，请检查容器到摄像头的访问是否被隔离。"}
	xiaomiProfileFailure  = go2rtcImportIssue{"xiaomi_stream_profile_failed", "小米接入服务未能取得确认的音视频参数。请先在米家查看设备直播，再重试测流。"}
	xiaomiMediaFailure    = go2rtcImportIssue{"xiaomi_first_media_missing", "摄像头连接已建立，但 NAS 未收到可用的视频分片。请重试测流。"}
	xiaomiDeadline        = go2rtcImportIssue{"xiaomi_first_frame_timeout", "摄像头在测流时间内未返回首帧。请先在米家确认摄像头当前能播放，再重试。"}
)

func (c *go2RTCXiaomi) diagnoseStream(ctx context.Context, id string) go2rtcImportIssue {
	diagnostic, cancel := context.WithTimeout(ctx, 22*time.Second)
	defer cancel()
	query := url.Values{"src": {id}, "video": {"h264,h265"}}
	status, body, err := c.request(diagnostic, http.MethodGet, "/api/streams", query, nil)
	return classifyGo2RTCStream(status, body, err, diagnostic.Err())
}

func classifyGo2RTCStream(status int, body []byte, requestErr, contextErr error) go2rtcImportIssue {
	if errors.Is(contextErr, context.DeadlineExceeded) {
		return xiaomiDeadline
	}
	if requestErr != nil || status == http.StatusUnauthorized || status == http.StatusForbidden {
		return xiaomiServiceFailure
	}
	switch status {
	case http.StatusOK:
		return xiaomiMediaFailure
	case http.StatusNotFound:
		return xiaomiRegisterFailure
	}
	// go2rtc can include the full producer URL, private addresses and vendor
	// authentication details in its message. Return only fixed categories.
	detail := strings.ToLower(string(body))
	switch {
	case strings.Contains(detail, "miss: auth:"), strings.Contains(detail, "invalid token"),
		strings.Contains(detail, "login required"), strings.Contains(detail, "unauthorized"),
		strings.Contains(detail, "status code 401"), strings.Contains(detail, "status code 403"):
		return xiaomiAuthFailure
	case strings.Contains(detail, "https://"), strings.Contains(detail, "no such host"),
		strings.Contains(detail, "cloud request"), strings.Contains(detail, "service token"):
		return xiaomiCloudFailure
	case strings.Contains(detail, "xiaomi: probe:"), strings.Contains(detail, "no audio"),
		strings.Contains(detail, "no video"), strings.Contains(detail, "no matching tracks"):
		return xiaomiProfileFailure
	case strings.Contains(detail, "dial tcp"), strings.Contains(detail, "read udp"),
		strings.Contains(detail, "write udp"), strings.Contains(detail, "network is unreachable"),
		strings.Contains(detail, "no route to host"), strings.Contains(detail, "connection refused"):
		return xiaomiNetworkFailure
	case strings.Contains(detail, "i/o timeout"), strings.Contains(detail, "deadline exceeded"):
		return xiaomiDeadline
	default:
		return xiaomiProfileFailure
	}
}
