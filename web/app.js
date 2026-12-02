'use strict';

const byId = id => document.getElementById(id);
const video = byId('video');
const status = byId('status');
const title = byId('preview-title');
const placeholder = byId('placeholder');
const placeholderTitle = byId('placeholder-title');
const placeholderDetail = byId('placeholder-detail');
const retry = byId('retry');
const refresh = byId('refresh');
const list = byId('channel-list');
const count = byId('channel-count');
const setup = byId('setup');
const setupFile = byId('setup-file');

let activeCamera;
let stopPlayback;

function setStatus(message, tone = 'idle') {
  if (status.textContent !== message) status.textContent = message;
  status.dataset.tone = tone;
}

function showPlaceholder(message, detail = '', action = '') {
  placeholderTitle.textContent = message;
  placeholderDetail.textContent = detail;
  placeholderDetail.hidden = !detail;
  retry.textContent = action;
  retry.hidden = !action;
  placeholder.hidden = false;
  video.hidden = true;
}

function clearPlayback() {
  stopPlayback?.();
  stopPlayback = undefined;
  video.pause();
  video.removeAttribute('src');
  video.load();
}

function selectCamera(camera) {
  clearPlayback();
  activeCamera = camera;
  title.textContent = camera?.name || '实时画面';
  video.setAttribute('aria-label', camera ? `${camera.name} 的实时画面` : '摄像头实时画面');
  for (const button of list.querySelectorAll('button')) {
    button.setAttribute('aria-pressed', String(button.dataset.id === camera?.id));
  }
}

function playCamera(camera) {
  selectCamera(camera);
  const source = `./streams/${encodeURIComponent(camera.id)}/index.m3u8`;
  let current = true;
  let hls;
  let connectionTimer;

  function failed() {
    if (!current) return;
    clearPlayback();
    setStatus('播放失败', 'error');
    showPlaceholder('无法播放这个通道', '请检查摄像头是否在线、EasyNVR 的 HLS 地址能否在 NAS 上访问，以及视频和音频是否为 H.264 / AAC。', '重试播放');
  }

  function playing() {
    clearTimeout(connectionTimer);
    setStatus('直播中', 'live');
  }

  function waiting() {
    if (!video.paused) setStatus('正在缓冲');
  }

  function paused() {
    if (video.readyState > 0) setStatus('已暂停');
  }

  function attemptPlay() {
    if (!current) return;
    video.play()?.catch(error => {
      if (!current) return;
      if (error.name === 'NotAllowedError') {
        clearTimeout(connectionTimer);
        setStatus('点击视频播放');
      } else if (error.name !== 'AbortError') {
        failed();
      }
    });
  }

  const events = { playing, waiting, pause: paused, error: failed, ended: failed };
  for (const [event, handler] of Object.entries(events)) video.addEventListener(event, handler);
  stopPlayback = () => {
    current = false;
    clearTimeout(connectionTimer);
    for (const [event, handler] of Object.entries(events)) video.removeEventListener(event, handler);
    hls?.destroy();
  };

  setStatus('正在连接');
  placeholder.hidden = true;
  video.hidden = false;
  video.muted = true;
  connectionTimer = setTimeout(failed, 25000);

  const Hls = window.Hls;
  if (Hls?.isSupported()) {
    hls = new Hls({ enableWorker: false });
    hls.on(Hls.Events.ERROR, (_event, data) => {
      if (data.fatal) failed();
    });
    hls.on(Hls.Events.MANIFEST_PARSED, attemptPlay);
    hls.loadSource(source);
    hls.attachMedia(video);
    return;
  }
  if (video.canPlayType('application/vnd.apple.mpegurl')) {
    video.src = source;
    attemptPlay();
    return;
  }

  clearPlayback();
  setStatus('浏览器不支持', 'error');
  showPlaceholder('当前浏览器无法播放 HLS', '请使用支持 HLS 的新版 Safari、Chrome 或 Edge 打开应用。');
}

function renderCameraList(cameras) {
  const items = document.createDocumentFragment();
  for (const camera of cameras) {
    const item = document.createElement('li');
    const button = document.createElement('button');
    button.className = 'channel';
    button.type = 'button';
    button.dataset.id = camera.id;
    button.textContent = camera.name;
    button.setAttribute('aria-pressed', String(activeCamera?.id === camera.id));
    button.addEventListener('click', () => {
      if (activeCamera?.id !== camera.id || !stopPlayback) playCamera(camera);
    });
    item.append(button);
    items.append(item);
  }
  list.replaceChildren(items);
  list.hidden = cameras.length === 0;
  count.hidden = cameras.length === 0;
  count.textContent = `${cameras.length} 路`;
}

async function readCameras() {
  if (refresh.disabled) return;
  refresh.disabled = true;
  refresh.textContent = '刷新中…';
  const controller = new AbortController();
  const fetchTimer = setTimeout(() => controller.abort(), 10000);
  try {
    const response = await fetch('./api/cameras', { cache: 'no-store', signal: controller.signal });
    const data = await response.json();
    if (!Array.isArray(data.cameras) && !data.error) throw new Error('Invalid camera list');
    if (!response.ok && !data.error) throw new Error('Failed to read camera list');

    setupFile.textContent = typeof data.setupFile === 'string' ? data.setupFile : '';
    setupFile.hidden = !setupFile.textContent;
    const cameras = (data.cameras || []).filter(camera =>
      typeof camera?.id === 'string' && camera.id && typeof camera.name === 'string' && camera.name);
    renderCameraList(cameras);
    setup.hidden = cameras.length > 0;
    if (cameras.length === 0) {
      selectCamera(undefined);
      if (data.error) {
        setStatus('配置异常', 'error');
        showPlaceholder('无法读取摄像头配置', typeof data.error === 'string' ? data.error : '请检查摄像头配置文件。', '重试读取');
      } else {
        setStatus('待配置');
        showPlaceholder('还没有可播放的通道', '添加 EasyNVR 的 HLS 通道后，这里会显示实时画面。');
      }
      return;
    }

    const previous = cameras.find(camera => camera.id === activeCamera?.id);
    playCamera(previous ?? cameras[0]);
  } catch {
    if (activeCamera) {
      refresh.textContent = '刷新失败，重试';
      return;
    }
    setStatus('读取失败', 'error');
    showPlaceholder('无法读取摄像头通道', '请检查应用服务是否正常，再试一次。', '重试读取');
  } finally {
    clearTimeout(fetchTimer);
    if (refresh.textContent === '刷新中…') refresh.textContent = '刷新通道';
    refresh.disabled = false;
  }
}

refresh.addEventListener('click', readCameras);
retry.addEventListener('click', () => {
  if (activeCamera) playCamera(activeCamera);
  else void readCameras();
});
void readCameras();
