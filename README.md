# EasyNVR 摄像头与录像

在 NAS 应用控制台添加 EasyNVR 通道后，可以在电脑或手机看直播、抓拍、录制和回放。电脑支持单画面和四分屏。录像保存在 NAS 的机械硬盘上，按摄像头和日期整理，可以在应用里按日期回放，也可以从 NAS 文件管理拷走。

应用 ID 为 `camera-viewer`。正式安装包支持 Linux ARM64 和 x64，需要支持在线商店的 NAS App Relay v3.1 构建。 [应用商店条目](https://github.com/JiyeHoo/nas-app-store/tree/main/apps/camera-viewer) · [控制台安装指南](https://github.com/JiyeHoo/nas-app-relay/blob/master/docs/app-store.md)

## 直接接入小米摄像头

1. 打开 NAS 应用，在「连接小米摄像头」点「安装并启动」。应用会自动下载并校验 EasyNVR 官方 Linux 安装包，在 NAS 上启动接入服务。以后 NAS 重启会恢复这项服务。
2. 通过迅雷私有云的手机入口或已配置 HTTPS 的 NAS 入口，打开「授权米家账号」。用绑定摄像头的账号按提示登录，再选择摄像头。在电脑上可点「手机扫码继续」，扫码打开手机配置页。
3. 应用验证视频分片后，点「查看直播」。如果摄像头有多路画面或暂时掉线，返回摄像头列表选择通道或重试。要录像时，先从「录像存储与设置」选择机械硬盘，再给对应摄像头开启自动录像。

首次安装接入服务需要下载约 135～146 MB 并预留约 700 MB 系统盘空间。官方程序的多个服务运行在同一个私有网络命名空间，应用通过回环接口访问授权与媒体。所需 Linux 环境为 ARM64 或 x64、可用的 TUN 和非特权用户网络命名空间。网络隔离组件随应用自动安装到自己的目录。 [完整接入设计](docs/xiaomi-onboarding.md)

## 添加已有的 HLS 通道

1. 在 EasyNVR「基础配置 → 分发与录像」开启 HLS。在设备的通道页确认画面可以播放，再打开「直播分享」并复制 HLS 一行的地址。常用通道可选择「永久」有效，分享地址请保存在 NAS 的应用配置内。 [EasyNVR 使用指南](https://www.easynvr.com/doc/easynvr_use.html)
2. 在 NAS 控制台的「应用商店」刷新并安装「EasyNVR 摄像头与录像」。打开应用，点「添加摄像头」，输入名称、粘贴刚复制的地址并测试。应用会检查 NAS 能否取得播放列表和首个视频片段。
3. 如需自动录像，在向导最后一步开启。没有选好录像盘时可以先看直播，稍后在「录像存储与设置」选择目录，再编辑摄像头开启录像。

应用读取可由 NAS 访问的局域网或本机 HLS 地址。建议使用 H.264 视频和 AAC 音频，便于在更多手机和浏览器上播放。分享地址过期时，可在摄像头的「编辑」中粘贴新的地址。

## 录像、回放与存储

- 「实时监控」可手动启停录像和抓拍。录像完成或手动停止后，片段会出现在「录像回放」。删除摄像头会保留已经保存的录像和抓拍。
- 「录像回放」支持按摄像头、日期和内容筛选，在页面内播放、拖动进度、调整倍速和下载。
- 「录像存储与设置」可更换目录、新建子文件夹和调整清理策略。录像按 `摄像头名/年月日/时间_摄像头名` 整理，抓拍进对应摄像头的「抓拍」目录。更换目录后，现有录像保留在原位置。
- 默认每 10 分钟保存一段，保留 14 天，录像总量上限 300 GB，磁盘预留 20 GB。达阈值时会从应用登记的最旧录像开始清理。无法腾出足够空间时，录制会暂停，直播可继续。
- 有 FFmpeg 时可开启自动封装 MP4，无需转码。未部署 FFmpeg 时，常见的 MPEG-TS 摄像头分片保存为 TS，浏览器同样可在回放页读取。带初始化段的 fMP4 流可直接保存为 MP4。

已有安装可以直接升级，旧 `cameras.json` 会继续读入，自动录像默认关闭。旧安装的工作目录如果位于系统盘，可以在应用中选择已授权的数据盘。录像清理依据应用私有索引，安装时应保留应用主目录作为备份的一部分。

## 小米智能摄像机 3 云台版

型号 `MJSXJ15CM` 对应米家型号 `chuangmi.camera.069a01`。EasyNVR 从 v7.7.417 起支持使用小米账号接入设备。先在 EasyNVR 中登录小米账号导入设备，确认通道能预览，再获取 HLS 分享地址。当前固件的直连播放及 HLS 导出需要在实际设备上验收。 [EasyNVR 版本记录](https://www.easynvr.com/changelog.html) · [小米设备规范](https://miot-spec.org/miot-spec-v2/instance?type=urn%3Amiot-spec-v2%3Adevice%3Acamera%3A0000A01C%3Achuangmi-069a01%3A4)

也可以用 go2rtc 先把摄像头的视频桥接为 RTSP，再把 RTSP 加入 EasyNVR 的 `PULL` 通道。需要兼容更多浏览器时，可在 go2rtc 的主机上转为 H.264 和 AAC。原始通道名为 `xiaomi_native` 时，可以这样增加兼容通道。 [go2rtc 兼容清单](https://go2rtc.org/internal/xiaomi/DEVICES.html) · [go2rtc FFmpeg 配置](https://go2rtc.org/internal/ffmpeg/)

```yaml
streams:
  xiaomi_compatible: 'ffmpeg:xiaomi_native#video=h264#audio=aac#width=1280'
```

go2rtc 和 EasyNVR 共用网络命名空间时，EasyNVR 可从 `rtsp://127.0.0.1:8554/xiaomi_compatible` 取流。

## 本地构建与运维

需要 Go 1.26 或更新版本。应用以单个二进制运行，前端资源内置。

```sh
go test -race ./...
mkdir -p dist
CGO_ENABLED=0 go build -trimpath -o dist/nas-camera-viewer .
```

控制台运行参数使用 `--home {{HOME_DIR}}` 和 `--recordings-dir {{WORKSPACE_DIR}}`。单独运行时，`--allowed-roots` 可指定逗号分隔的录像目录授权范围，`--config` 可继续指定旧摄像头配置文件。摄像头地址、录像策略和录像索引位于应用私有目录。服务绑定本机回环地址，由带登录校验的 NAS App Relay 网关提供访问。
