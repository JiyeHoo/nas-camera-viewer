# EasyNVR 摄像头直播（预览）

家里已有通过 EasyNVR 接入的摄像头时，可以在 NAS 应用控制台打开实时画面，按名称切换通道。应用通过控制台网关播放 EasyNVR 提供的 HLS 视频流，在观看页面沿用控制台登录。录像和回放在 EasyNVR 管理，云台可继续用米家操作。

当前预览版 `0.1.1`，应用 ID `camera-viewer`，支持具备在线应用商店的 NAS App Relay v3.1 和 Linux arm64 / x64。 [控制台安装指南](https://github.com/JiyeHoo/nas-app-relay/blob/master/docs/app-store.md)

## 安装和观看

1. 在 NAS 控制台打开「应用商店」，点击「刷新商店」，安装「EasyNVR 摄像头直播（预览）」并打开。默认网关路径为 `/openclaw/apps/camera-viewer/`。
2. 初次启动会在应用的主目录生成 `cameras.json`，文件权限为 `0600`。空通道页面会显示完整路径。管理员在 NAS 上编辑这个文件，按下方格式录入一条或多条通道。
3. 保存文件，回到应用点击「刷新通道」，再选中摄像头播放。更新配置无需重启。

```json
[
  {
    "id": "living-room",
    "name": "客厅",
    "hlsUrl": "http://192.168.1.20:10000/live/example/index.m3u8"
  }
]
```

示例地址仅展示格式。每个 `id` 必须唯一，使用小写字母、数字或连字符，且以小写字母或数字开头。`hlsUrl` 填 EasyNVR 播放列表的完整 HTTP(S) 地址，使用可由 NAS 直接访问的私有 IP 或回环 IP，路径以 `.m3u8` 结尾。播放列表及其分片须来自同一主机、端口和流目录。HTTPS 地址需通过 NAS 的证书校验。

地址可以带 EasyNVR 生成的签名查询参数，应用会在同一服务和流目录内跟随播放会话跳转。优先选取可在局域网内持续访问的播放地址。若签名失效，请管理员在 EasyNVR 更新地址，并替换 NAS 上的 `hlsUrl`。米家和 EasyNVR 账号由各自服务管理。

## 准备 EasyNVR 播放源

1. 在 EasyNVR 的「基础配置 → 分发与录像」启用 HLS。实测 v7.7.423 的 Linux ARM64 安装包默认关闭 HLS，对应 `configs/sms.toml` 中的 `[hlsConfig].enable`。 [EasyNVR 系统设置手册](https://www.easynvr.com/doc/easynvr_use.html#_1-%E5%9F%BA%E7%A1%80%E9%85%8D%E7%BD%AE)
2. 在「设备列表 → 通道列表 → 直播预览」确认画面，选择 HLS。在提供「视频广场」的版本中，可从对应通道的直播界面切换到 HLS。 [EasyNVR 通道操作手册](https://www.tsingsee.com/uploadfile/202512/1766483795.pdf#page=22) · [视频广场手册](https://www.tsingsee.com/download/easynvr/EasyNVR-yj.pdf#page=11)
3. 在 v7.7.423 的通道页打开「直播分享」，选择有效时间，从 HLS 一行复制 `.m3u8` 地址。需要持续观看时可选「永久」，保留 EasyNVR 拉流鉴权，并将分享地址保存在 NAS 的 `cameras.json`。其他版本可以从浏览器开发者工具的「网络」面板找出 HLS 播放时请求的 `.m3u8` 地址。 [EasyNVR 直播共享手册](https://www.tsingsee.com/uploadfile/202512/1766483795.pdf#page=25)
4. 在 NAS 上确认地址返回的第一行是 `#EXTM3U`，并确认视频分片可取到。跨浏览器观看优先用 H.264 视频和 AAC 音频。 [EasyNVR 编码规格](https://www.easynvr.com/download.html)

## 小米智能摄像机 3 云台版

型号 `MJSXJ15CM` 对应米家型号 `chuangmi.camera.069a01`。go2rtc 上游已将它列入兼容清单，记录的协议为 CS2/TCP，音视频编码为 HEVC 和 Opus。 [小米设备规范](https://miot-spec.org/miot-spec-v2/instance?type=urn%3Amiot-spec-v2%3Adevice%3Acamera%3A0000A01C%3Achuangmi-069a01%3A4) · [go2rtc 兼容清单](https://go2rtc.org/internal/xiaomi/DEVICES.html)

**优先试用 EasyNVR 内置「小米」插件。** 官方从 v7.7.417 起支持通过小米账号添加设备，v7.7.423 更新了小米设备管理。使用设备所属的米家账号在 EasyNVR 里导入摄像头，先确认通道可以预览，再按上一节确认能否提供 NAS 可读取的 HLS 地址。本型号和当前固件的插件直播、HLS 导出仍待真机确认。 [EasyNVR 版本记录](https://www.easynvr.com/changelog.html) · [EasyNVR 下载](https://www.easynvr.com/download.html)

**需要单独桥接时，用 go2rtc 转 RTSP。** go2rtc 与摄像头须在同一局域网，用设备所属的米家账号授权，每次建立连接需要联网取得加密密钥。先确认 go2rtc 的 RTSP 输出能播放，再在 EasyNVR 添加 `PULL` 类型设备，最后把 EasyNVR 的 HLS 地址录入 NAS 应用。go2rtc 和 EasyNVR 共用网络命名空间时，可把 go2rtc 的 HTTP 和 RTSP 服务绑定到 `127.0.0.1`。 [米家授权与网络要求](https://go2rtc.org/internal/xiaomi/) · [go2rtc RTSP 说明](https://go2rtc.org/internal/rtsp/) · [go2rtc 访问设置](https://go2rtc.org/#security) · [EasyNVR 使用指南](https://www.easynvr.com/doc/easynvr_use.html)

如果 go2rtc 中原始通道名为 `xiaomi_native`，可给 EasyNVR 使用以下兼容通道。此方式需要 go2rtc 所在主机安装 FFmpeg 5.0 或更新版本。该配置将 H.265 转成 H.264、Opus 转成 AAC，并把直播宽度设为 1280。 [go2rtc FFmpeg 配置](https://go2rtc.org/internal/ffmpeg/)

```yaml
streams:
  xiaomi_compatible: 'ffmpeg:xiaomi_native#video=h264#audio=aac#width=1280'
```

在同一网络命名空间中，EasyNVR 可使用 `rtsp://127.0.0.1:8554/xiaomi_compatible` 拉流。目标真机的当前固件、连续播放、断线重连和 EasyNVR 输出仍待联调验收。

## 本地构建

使用 Go 1.26 或更新版本。

```sh
go test ./...
CGO_ENABLED=0 go build -trimpath -o dist/nas-camera-viewer .
```

预览版已在 Debian ARM64 上用 EasyNVR v7.7.423 和合成 RTSP 流验证签名地址、播放列表及媒体分片。用户摄像头的当前固件仍需在实际 NAS 网络中验收。
