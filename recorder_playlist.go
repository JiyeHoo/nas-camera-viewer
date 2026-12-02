package main

import (
	"errors"
	"math"
	"strconv"
	"strings"
	"time"
)

const (
	recorderPlaylistSegments = 4096
	recorderMasterVariants   = 32
)

type recorderRange struct {
	offset int64
	length int64
}

type recorderAsset struct {
	uri        string
	rangeValue recorderRange
}

type recorderSegment struct {
	recorderAsset
	init          recorderAsset
	sequence      uint64
	duration      float64
	discontinuity uint64
	reset         bool
	gap           bool
	start         time.Time
}

type recorderVariant struct {
	uri       string
	bandwidth uint64
}

type recorderPlaylist struct {
	variants []recorderVariant
	segments []recorderSegment
	target   time.Duration
	ended    bool
}

func parseRecorderPlaylist(data []byte) (recorderPlaylist, error) {
	lines := strings.Split(string(data), "\n")
	if strings.TrimSpace(lines[0]) != "#EXTM3U" {
		return recorderPlaylist{}, errors.New("EasyNVR 返回的内容不是 HLS 播放列表")
	}
	list := recorderPlaylist{target: 6 * time.Second}
	var sequence, discontinuity, nextBandwidth uint64
	var nextVariant, reset, gap bool
	var duration float64
	var init recorderAsset
	var nextStart time.Time
	var byteRangeSpec string
	for _, raw := range lines[1:] {
		line := strings.TrimSpace(raw)
		if len(line) > 8192 {
			return recorderPlaylist{}, errors.New("HLS 播放列表字段超出长度限制")
		}
		switch {
		case line == "":
			continue
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			value, err := parseRecorderNumber(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"))
			if err != nil || len(list.segments) != 0 {
				return recorderPlaylist{}, errors.New("HLS 媒体序号无效")
			}
			sequence = value
		case strings.HasPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:"):
			value, err := parseRecorderNumber(strings.TrimPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:"))
			if err != nil || len(list.segments) != 0 {
				return recorderPlaylist{}, errors.New("HLS 断点序号无效")
			}
			discontinuity = value
		case strings.HasPrefix(line, "#EXT-X-TARGETDURATION:"):
			value, err := parseRecorderNumber(strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:"))
			if err != nil || value == 0 || value > 120 {
				return recorderPlaylist{}, errors.New("HLS 直播切片时长超出支持范围")
			}
			list.target = time.Duration(value) * time.Second
		case strings.HasPrefix(line, "#EXTINF:"):
			value, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			seconds, err := strconv.ParseFloat(value, 64)
			if err != nil || math.IsNaN(seconds) || seconds <= 0 || seconds > 120 {
				return recorderPlaylist{}, errors.New("HLS 直播切片时长无效")
			}
			duration = seconds
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			attrs := parseRecorderAttributes(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			nextBandwidth, _ = strconv.ParseUint(attrs["BANDWIDTH"], 10, 64)
			nextVariant = true
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			attrs := parseRecorderAttributes(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			if attrs["URI"] == "" {
				return recorderPlaylist{}, errors.New("HLS 没有提供 fMP4 初始化片段")
			}
			init = recorderAsset{uri: attrs["URI"]}
			if attrs["BYTERANGE"] != "" {
				var err error
				init.rangeValue, err = parseRecorderRange(attrs["BYTERANGE"], 0, false)
				if err != nil {
					return recorderPlaylist{}, err
				}
			}
		case strings.HasPrefix(line, "#EXT-X-BYTERANGE:"):
			byteRangeSpec = strings.TrimPrefix(line, "#EXT-X-BYTERANGE:")
		case strings.HasPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:"):
			nextStart, _ = time.Parse(time.RFC3339Nano, strings.TrimPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:"))
		case line == "#EXT-X-DISCONTINUITY":
			discontinuity++
			reset = true
			nextStart = time.Time{}
		case line == "#EXT-X-GAP":
			gap = true
		case line == "#EXT-X-ENDLIST":
			list.ended = true
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			attrs := parseRecorderAttributes(strings.TrimPrefix(line, "#EXT-X-KEY:"))
			if attrs["METHOD"] != "NONE" {
				return recorderPlaylist{}, errors.New("录制暂不支持加密 HLS")
			}
		case strings.HasPrefix(line, "#EXT-X-DEFINE:") || strings.HasPrefix(line, "#EXT-X-CONTENT-STEERING:"):
			return recorderPlaylist{}, errors.New("录制暂不支持 HLS 变量或路由标记")
		case strings.HasPrefix(line, "#"):
			continue
		default:
			if nextVariant {
				if len(list.variants) >= recorderMasterVariants {
					return recorderPlaylist{}, errors.New("HLS 视频清晰度选项过多")
				}
				list.variants = append(list.variants, recorderVariant{uri: line, bandwidth: nextBandwidth})
				nextVariant = false
				continue
			}
			if duration == 0 || len(list.segments) >= recorderPlaylistSegments {
				return recorderPlaylist{}, errors.New("HLS 录像分片数量或时长无效")
			}
			segment := recorderSegment{
				recorderAsset: recorderAsset{uri: line}, init: init, sequence: sequence,
				duration: duration, discontinuity: discontinuity, reset: reset, gap: gap, start: nextStart,
			}
			if byteRangeSpec != "" {
				var previous recorderSegment
				if len(list.segments) > 0 {
					previous = list.segments[len(list.segments)-1]
				}
				var err error
				segment.rangeValue, err = parseRecorderRange(byteRangeSpec, previous.rangeValue.offset+previous.rangeValue.length,
					previous.uri == line && previous.rangeValue.length > 0)
				if err != nil {
					return recorderPlaylist{}, err
				}
			}
			list.segments = append(list.segments, segment)
			sequence++
			if !nextStart.IsZero() {
				nextStart = nextStart.Add(time.Duration(duration * float64(time.Second)))
			}
			reset, gap, duration, byteRangeSpec = false, false, 0, ""
		}
	}
	if len(list.variants) > 0 && len(list.segments) > 0 || nextVariant || duration != 0 || byteRangeSpec != "" {
		return recorderPlaylist{}, errors.New("HLS 播放列表结构不完整")
	}
	return list, nil
}

func parseRecorderNumber(raw string) (uint64, error) {
	number, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 63)
	return number, err
}

func parseRecorderRange(raw string, previousEnd int64, hasPrevious bool) (recorderRange, error) {
	length, offset, explicit := strings.Cut(raw, "@")
	count, err := strconv.ParseInt(length, 10, 64)
	if err != nil || count <= 0 || count > mediaLimit {
		return recorderRange{}, errors.New("HLS 字节片段大小无效")
	}
	position := previousEnd
	if explicit {
		position, err = strconv.ParseInt(offset, 10, 64)
	}
	if err != nil || !explicit && !hasPrevious || position < 0 || position > 999_999_999_999-count {
		return recorderRange{}, errors.New("HLS 字节片段偏移无效")
	}
	return recorderRange{offset: position, length: count}, nil
}

func parseRecorderAttributes(raw string) map[string]string {
	result := make(map[string]string)
	for raw != "" {
		name, tail, found := strings.Cut(raw, "=")
		if !found {
			break
		}
		raw = tail
		if strings.HasPrefix(raw, "\"") {
			value, rest, found := strings.Cut(raw[1:], "\"")
			if !found {
				break
			}
			result[strings.TrimSpace(name)] = value
			raw = strings.TrimPrefix(rest, ",")
			continue
		}
		value, rest, _ := strings.Cut(raw, ",")
		result[strings.TrimSpace(name)] = strings.TrimSpace(value)
		raw = rest
	}
	return result
}
