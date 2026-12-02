'use strict';

const $ = id => document.getElementById(id);
const appViews = ['live', 'recordings', 'storage'];
const compact = matchMedia('(max-width: 860px)');
const palette = matchMedia('(prefers-color-scheme: dark)');
const storageForm = $('storage-form');
const editForm = $('edit-form');
const liveStage = $('video-stage');
const playbackVideo = $('recording-video');
const feeds = new Map();
const streamStates = new Map();
const datePrinter = new Intl.DateTimeFormat('zh-CN', {month:'2-digit', day:'2-digit'});
const timePrinter = new Intl.DateTimeFormat('zh-CN', {hour:'2-digit', minute:'2-digit', hour12:false});
const fullDate = new Intl.DateTimeFormat('zh-CN', {year:'numeric', month:'2-digit', day:'2-digit', hour:'2-digit', minute:'2-digit', hour12:false});
const state = {
  view: 'live', cameras: [], camerasLoaded: false, cameraId: '', quad: false, muted: true,
  storage: null, storageDirty: false, wizardStep: 1, wizardProbed: '', editId: '', editURL: '',
  filter: {cameraId:'', date:localDate(), type:'video', page:1}, library: null, directory: null,
};

function element(tag, className, label) {
  const item = document.createElement(tag);
  if (className) item.className = className;
  if (label !== undefined) item.textContent = label;
  return item;
}

function button(className, label, action) {
  const item = element('button', className, label);
  item.type = 'button';
  item.addEventListener('click', action);
  return item;
}

function icon(path) {
  const namespace = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(namespace, 'svg');
  const outline = document.createElementNS(namespace, 'path');
  svg.setAttribute('viewBox', '0 0 24 24');
  svg.setAttribute('aria-hidden', 'true');
  outline.setAttribute('d', path);
  svg.append(outline);
  return svg;
}

function message(id, value = '') {
  const target = $(id);
  target.textContent = value;
  target.hidden = !value;
}

function toast(value) {
  const item = element('div', 'toast', value);
  $('toasts').replaceChildren(item);
  setTimeout(() => item.remove(), 3600);
}

function pending(control, work) {
  if (control.disabled) return;
  control.disabled = true;
  control.setAttribute('aria-busy','true');
  return Promise.resolve().then(work).finally(() => {
    control.disabled = false;
    control.removeAttribute('aria-busy');
  });
}

async function api(path, {method = 'GET', json, blob, timeout = 30000} = {}) {
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), timeout);
  try {
    const headers = {Accept:'application/json'};
    let body;
    if (json !== undefined) {
      headers['Content-Type'] = 'application/json';
      body = JSON.stringify(json);
    } else if (blob) {
      headers['Content-Type'] = 'image/jpeg';
      body = blob;
    }
    const response = await fetch(`./api/${path}`, {method, headers, body, signal:controller.signal, cache:'no-store'});
    if (response.status === 204) return {};
    const data = response.headers.get('content-type')?.includes('application/json') ? await response.json() : {};
    if (!response.ok) {
      if (response.status === 401) throw new Error('登录已过期，请重新打开应用。');
      const error = new Error(typeof data.message === 'string' ? data.message : `NAS 请求失败（${response.status}），请重试。`);
      if (typeof data.code === 'string') error.code = data.code;
      throw error;
    }
    return data;
  } catch (error) {
    if (error.name === 'AbortError') throw new Error('NAS 响应超时，请稍后重试。');
    if (error instanceof TypeError) throw new Error('无法连接 NAS，请检查网络后重试。');
    throw error;
  } finally {
    clearTimeout(timer);
  }
}

function localDate(offset = 0) {
  const date = new Date();
  date.setDate(date.getDate() + offset);
  const pad = number => String(number).padStart(2,'0');
  return `${date.getFullYear()}-${pad(date.getMonth() + 1)}-${pad(date.getDate())}`;
}

function readableDate(value, formatter, fallback = '') {
  const date = new Date(value);
  return value && Number.isFinite(date.valueOf()) ? formatter.format(date) : fallback;
}

function duration(value, full = false) {
  const seconds = Math.max(0,Math.floor(value));
  const parts = [Math.floor(seconds / 3600), Math.floor(seconds / 60) % 60, seconds % 60];
  return (full || parts[0] ? parts : parts.slice(1)).map(number => String(number).padStart(2,'0')).join(':');
}

function bytes(value) {
  if (typeof value !== 'number' || !Number.isFinite(value)) return '—';
  const units = ['B','KB','MB','GB','TB','PB'];
  const power = Math.min(units.length - 1,Math.floor(Math.log10(Math.max(1,value)) / 3));
  const amount = value / 1000 ** power;
  return `${new Intl.NumberFormat('zh-CN', {maximumFractionDigits:amount < 10 && power ? 2 : 1}).format(amount)} ${units[power]}`;
}

function showDialog(id) {
  const dialog = $(id);
  if (!dialog.open) dialog.showModal();
  return dialog;
}

function listenChange(query, callback) {
  if (query.addEventListener) query.addEventListener('change',callback);
  else query.addListener(callback);
}

function setTheme() {
  let saved;
  try { saved = localStorage.getItem('camera-viewer-theme'); } catch { /* The browser may block storage. */ }
  const theme = saved === 'dark' || saved === 'light' ? saved : palette.matches ? 'dark' : 'light';
  document.documentElement.dataset.theme = theme;
  $('theme-toggle').setAttribute('aria-label', theme === 'dark' ? '切换到浅色模式' : '切换到深色模式');
  $('theme-toggle').setAttribute('aria-pressed', String(theme === 'dark'));
}

function setView(name) {
  if (!appViews.includes(name)) return;
  const changed = state.view !== name;
  state.view = name;
  for (const view of appViews) $(`view-${view}`).hidden = view !== name;
  for (const nav of document.querySelectorAll('.top-tabs [data-view],.mobile-tabs [data-view]')) {
    if (nav.dataset.view === name) nav.setAttribute('aria-current','page');
    else nav.removeAttribute('aria-current');
  }
  if (changed) window.scrollTo(0,0);
  refreshFeeds();
  if (name === 'recordings') void loadLibrary();
  if (name === 'storage') void loadStorage();
}

function streamPlayback(video, source, {mode = 'hls', live = false, slowStart = false, stateChange}) {
  let driver;
  let disposed = false;
  let timer;
  let failed = false;
  const emit = (status, reason) => { if (!disposed) stateChange(status,reason); };
  const clear = () => clearTimeout(timer);
  const failure = reason => {
    if (failed || disposed) return;
    failed = true;
    clear();
    emit('error',reason);
  };
  const attempt = () => {
    if (disposed || failed) return;
    video.play()?.catch(error => {
      if (error.name === 'NotAllowedError') {
        clear();
        emit('tap');
      } else if (error.name !== 'AbortError') failure();
    });
  };
  const arm = () => {
    clear();
    timer = setTimeout(() => failure(), slowStart && !video.classList.contains('is-ready') ? 44000 : 27000);
  };
  const handlers = {
    loadeddata() { video.classList.add('is-ready'); },
    playing() { clear(); video.classList.add('is-ready'); emit('playing'); },
    waiting() { if (live && !video.paused) { emit('waiting'); arm(); } },
    pause() { if (video.readyState && !video.ended) emit('paused'); },
    error() { failure(); },
    ended() { clear(); emit('ended'); },
  };
  for (const [event, handler] of Object.entries(handlers)) video.addEventListener(event,handler);
  emit('connecting');
  arm();
  if (mode === 'file') {
    video.src = source;
    attempt();
  } else if (window.Hls?.isSupported()) {
    const Hls = window.Hls;
    const settings = {enableWorker:false};
    if (slowStart && Hls.DefaultConfig.manifestLoadPolicy?.default) {
      settings.manifestLoadPolicy = {default: {...Hls.DefaultConfig.manifestLoadPolicy.default, maxTimeToFirstByteMs:39000, maxLoadTimeMs:42000}};
    }
    driver = new Hls(settings);
    driver.on(Hls.Events.ERROR, (_event, data) => {
      if (data.fatal) failure();
    });
    driver.on(Hls.Events.MANIFEST_PARSED,attempt);
    driver.loadSource(source);
    driver.attachMedia(video);
  } else if (video.canPlayType('application/vnd.apple.mpegurl')) {
    video.src = source;
    attempt();
  } else {
    failure('当前浏览器不支持 HLS。请使用新版 Safari、Chrome 或 Edge。');
  }
  return {
    play:attempt,
    destroy() {
      disposed = true;
      clear();
      for (const [event, handler] of Object.entries(handlers)) video.removeEventListener(event,handler);
      driver?.destroy();
      video.pause();
      video.removeAttribute('src');
      video.load();
      video.classList.remove('is-ready');
    },
  };
}

const statusText = {
  connecting:'正在连接', playing:'直播中', waiting:'正在缓冲', paused:'已暂停', tap:'点击播放', error:'连接失败', ended:'直播已结束',
};
const currentCamera = () => state.cameras.find(camera => camera.id === state.cameraId);
const cameraPath = id => `cameras/${encodeURIComponent(id)}`;

function paintLiveControls() {
  const camera = currentCamera();
  if (!camera) return;
  const quad = state.quad && !compact.matches;
  const display = feeds.get(camera.id)?.status;
  $('active-cam-title').textContent = quad ? '四分屏' : camera.name;
  const status = $('live-status');
  const count = [...feeds.values()].filter(feed => feed.status === 'playing').length;
  const label = quad ? (count ? `${count} 路直播中` : '等待画面') : statusText[display] || '等待连接';
  if (status.textContent !== label) status.textContent = label;
  status.dataset.tone = quad ? (count ? 'live' : 'idle') : display === 'playing' ? 'live' : display === 'error' ? 'error' : 'idle';
  $('recording-status').hidden = !camera.recording || quad;
  $('recording-status').title = camera.recordMode === 'manual' ? '手动录像' : '自动录像';
  $('record-toggle').setAttribute('aria-pressed',String(Boolean(camera.recording)));
  $('record-toggle-text').textContent = camera.recording ? '停止录像' : '开始录像';
  $('snapshot').disabled = quad || display !== 'playing' || $('snapshot').hasAttribute('aria-busy');
  $('fullscreen').disabled = quad || !feeds.get(camera.id)?.video.classList.contains('is-ready');
  $('mute-toggle').hidden = quad;
  $('mute-toggle').textContent = state.muted ? '开启声音' : '关闭声音';
  $('mute-toggle').setAttribute('aria-pressed',String(!state.muted));
  $('grid-mode').textContent = quad ? '返回单画面' : '切换四分屏';
  $('grid-mode').setAttribute('aria-pressed',String(quad));
  $('player-toolbar').hidden = quad;
  paintRecordTimers();
}

function paintRecordTimers() {
  for (const camera of state.cameras) {
    const started = Date.parse(camera.recStartedAt);
    const value = camera.recording && Number.isFinite(started) ? duration((Date.now() - started) / 1000,true) : '';
    if (camera.id === state.cameraId && $('recording-timer').textContent !== value) $('recording-timer').textContent = value;
    const feed = feeds.get(camera.id);
    if (!feed) continue;
    feed.rec.hidden = !camera.recording;
    const label = value ? `REC ${value}` : 'REC';
    if (feed.rec.textContent !== label) feed.rec.textContent = label;
  }
}

function cameraState(camera) {
  const feed = feeds.get(camera.id);
  if (feed) return statusText[feed.status] || '等待连接';
  if (camera.online !== undefined) return camera.online ? '在线' : '未连通';
  return streamStates.has(camera.id) ? '未播放' : '待播放';
}

function paintCameraStatuses() {
  for (const target of $('camera-list').querySelectorAll('[data-camera-status]')) {
    const camera = state.cameras.find(item => item.id === target.dataset.cameraStatus);
    if (!camera) continue;
    const label = camera.recordError || `${cameraState(camera)}${camera.recording ? ' · 录制中' : ''}`;
    target.title = label;
    if (target.textContent !== label) target.textContent = label;
    target.classList.toggle('camera-recording',Boolean(camera.recording || camera.recordError));
  }
}

function chooseCamera(id) {
  state.cameraId = id;
  state.quad = false;
  for (const target of $('camera-list').querySelectorAll('[data-camera-select]')) {
    target.setAttribute('aria-pressed',String(target.dataset.cameraSelect === id));
  }
  refreshFeeds();
}

function renderCameraList() {
  const list = $('camera-list');
  const signature = state.cameras.map(({id, name}) => [id,name]);
  const encoded = JSON.stringify(signature);
  if (list.dataset.entries !== encoded) {
    list.dataset.entries = encoded;
    list.replaceChildren(...state.cameras.map(camera => {
      const item = element('li','camera-row');
      const select = button('camera-select',undefined,() => chooseCamera(camera.id));
      select.dataset.cameraSelect = camera.id;
      const thumb = element('span','camera-thumb');
      thumb.append(icon('m6 4 14 8-14 8z'));
      const detail = element('span');
      const label = element('small');
      label.dataset.cameraStatus = camera.id;
      detail.append(element('strong',undefined,camera.name),label);
      select.append(thumb,detail);
      const edit = button('btn ghost sm','编辑',() => void openEdit(camera.id,edit));
      edit.setAttribute('aria-label',`编辑${camera.name}`);
      item.append(select,edit);
      return item;
    }));
  }
  $('camera-list-title').textContent = `全部摄像头（${state.cameras.length}）`;
  for (const target of list.querySelectorAll('[data-camera-select]')) {
    target.setAttribute('aria-pressed',String(target.dataset.cameraSelect === state.cameraId));
  }
  paintCameraStatuses();
}

function cameraFeed(camera, quad) {
  const frame = element('div','feed');
  const video = element('video');
  video.playsInline = true;
  video.muted = quad || state.muted;
  video.controls = !quad;
  video.preload = 'none';
  video.setAttribute('aria-label',`${camera.name}实时画面`);
  const overlay = element('div','feed-overlay');
  const hint = element('span');
  const detail = element('small');
  const play = button('btn sm','播放',() => feed.player?.play());
  play.hidden = true;
  overlay.append(hint,detail,play);
  const labels = element('div','feed-labels');
  const name = element('span','feed-name',camera.name);
  const rec = element('span','feed-rec','REC');
  rec.hidden = !camera.recording;
  labels.append(name,rec);
  const feed = {frame, video, rec, name, status:'connecting'};
  frame.append(video,overlay,labels);
  if (quad) {
    const open = button('feed-open',undefined,() => chooseCamera(camera.id));
    open.setAttribute('aria-label',`放大${camera.name}`);
    frame.append(open);
  }
  const directXiaomi = /^go2rtc-[a-f0-9]{24}$/.test(camera.id);
  const mountPlayer = compatibility => {
    const playlist = compatibility ? 'video-only.m3u8' : 'index.m3u8';
    feed.player = streamPlayback(video,`./streams/${encodeURIComponent(camera.id)}/${playlist}`, {live:true, slowStart:directXiaomi, stateChange(status, reason) {
      if (status === 'error' && directXiaomi && !compatibility) {
        queueMicrotask(() => {
          if (feeds.get(camera.id) !== feed) return;
          feed.player?.destroy();
          mountPlayer(true);
        });
        return;
      }
      feed.status = status;
      streamStates.set(camera.id,status);
      overlay.hidden = status === 'playing' || status === 'paused' || status === 'waiting' && video.classList.contains('is-ready');
      hint.textContent = statusText[status] || '';
      const advice = directXiaomi
        ? '确认摄像头在线。部分浏览器需要设备支持 H.265 解码。'
        : '确认 EasyNVR 通道和 HLS 分享地址可用，并检查是否使用 H.264 视频和 AAC 音频。';
      detail.textContent = status === 'error' && !quad ? (reason || advice) : '';
      play.hidden = quad || status !== 'tap';
      paintLiveControls();
      paintCameraStatuses();
    }});
  };
  return {feed, start() { mountPlayer(false); }};
}

let feedSignature;
function refreshFeeds(force = false) {
  const active = currentCamera();
  const quad = state.quad && !compact.matches;
  const live = state.view === 'live' && active;
  const groups = live ? (quad ? [active,...state.cameras.filter(camera => camera.id !== active.id)].slice(0,4) : [active]) : [];
  const key = JSON.stringify([quad,...groups.map(camera => [camera.id,camera.name])]);
  if (force || key !== feedSignature) {
    feedSignature = key;
    for (const feed of feeds.values()) feed.player?.destroy();
    feeds.clear();
    liveStage.replaceChildren();
    liveStage.classList.toggle('quad',Boolean(quad && live));
    const startFeeds = [];
    for (const camera of groups) {
      const {feed,start} = cameraFeed(camera,quad);
      feeds.set(camera.id,feed);
      liveStage.append(feed.frame);
      startFeeds.push(start);
    }
    if (quad && live) {
      for (let slot = groups.length; slot < 4; slot++) liveStage.append(element('div','feed feed-empty','空闲通道'));
    }
    for (const start of startFeeds) start();
  }
  paintLiveControls();
  paintCameraStatuses();
}

let cameraRequest = 0;
let cameraLoads = 0;
async function loadCameras({quiet = false, selectId, newCamera, force = false} = {}) {
  if (quiet && cameraLoads) return;
  const request = ++cameraRequest;
  cameraLoads++;
  try {
    const result = await api('cameras');
    if (request !== cameraRequest) return;
    if (result.error) throw new Error(result.error);
    if (!Array.isArray(result.cameras)) throw new Error('无法读取摄像头，请重试。');
    state.cameras = result.cameras;
    state.camerasLoaded = true;
    $('live-loading').hidden = true;
    $('live-error').hidden = true;
    $('live-empty').hidden = Boolean(state.cameras.length);
    $('live-main').hidden = !state.cameras.length;
    state.cameraId = state.cameras.find(camera => camera.id === selectId)?.id ||
      (newCamera ? state.cameras.find(camera => !newCamera.has(camera.id))?.id : '') ||
      currentCamera()?.id || state.cameras[0]?.id || '';
    renderCameraList();
    refreshFeeds(force);
  } catch (error) {
    if (request !== cameraRequest) return;
    $('live-loading').hidden = true;
    if (!quiet || !state.camerasLoaded) {
      $('live-error-text').textContent = error.message;
      $('live-error').hidden = false;
    }
  } finally {
    cameraLoads--;
  }
}

async function toggleRecording() {
  const camera = currentCamera();
  if (!camera) return;
  try {
    await api(`${cameraPath(camera.id)}/record/${camera.recording ? 'stop' : 'start'}`, {method:'POST'});
    await loadCameras();
    toast(camera.recording ? '录像已停止，可在回放中查看已保存的片段。' : '已请求开始录像。');
  } catch (error) { toast(error.message); }
}

async function takeSnapshot() {
  const camera = currentCamera();
  const video = feeds.get(camera?.id)?.video;
  if (!camera || !video?.videoWidth || video.readyState < 2) return;
  try {
    const canvas = element('canvas');
    const scale = Math.min(1,1920 / Math.max(video.videoWidth,video.videoHeight));
    canvas.width = Math.max(1,Math.round(video.videoWidth * scale));
    canvas.height = Math.max(1,Math.round(video.videoHeight * scale));
    canvas.getContext('2d').drawImage(video,0,0,canvas.width,canvas.height);
    const blob = await new Promise(resolve => canvas.toBlob(resolve,'image/jpeg',.88));
    if (!blob) throw new Error('当前画面无法抓拍。');
    await api(`${cameraPath(camera.id)}/snapshot`,{method:'POST',blob});
    toast('抓拍已保存，可在录像回放中查看。');
  } catch (error) { toast(error.message); }
}

function enterFullscreen() {
  const video = feeds.get(state.cameraId)?.video;
  if (!video) return;
  if (video.requestFullscreen) void video.requestFullscreen().catch(() => toast('当前浏览器未能进入全屏。'));
  else if (video.webkitEnterFullscreen) video.webkitEnterFullscreen();
  else toast('当前浏览器未提供全屏功能。');
}

function showProbe(id, text = '', tone = '') {
  const output = $(id);
  output.textContent = text;
  output.dataset.tone = tone;
}

async function probeAddress(input, status, accepted) {
  if (!input.reportValidity()) return;
  const hlsUrl = input.value.trim();
  showProbe(status,'正在检查播放列表和首个片段…');
  try {
    const result = await api('cameras/probe',{method:'POST',json:{hlsUrl}});
    if (input.value.trim() !== hlsUrl) return;
    if (!result.ok) throw new Error(result.message || 'NAS 无法读取视频片段。');
    const elapsed = Number.isFinite(result.elapsedMs) ? `（${(result.elapsedMs / 1000).toFixed(1)} 秒）` : '';
    showProbe(status,`测试通过，首个片段可读取${elapsed}。`,'ok');
    accepted(hlsUrl);
  } catch (error) {
    if (input.value.trim() === hlsUrl) showProbe(status,error.message,'error');
  }
}

function paintWizardStorage() {
  const settings = state.storage?.settings;
  const disk = state.storage?.current;
  $('wizard-folder').textContent = settings?.recordingsDir || '';
  $('wizard-folder').hidden = !settings?.recordingsDir;
  $('wizard-volume').textContent = disk && Number.isFinite(disk.freeBytes) ? `${diskLabel(disk)}剩余 ${bytes(disk.freeBytes)}` : '';
  const ready = Boolean(settings?.recordingsDir && disk?.writable);
  $('wizard-storage-setup').hidden = ready;
  $('wizard-record').disabled = !ready;
  if (!ready) $('wizard-record').checked = false;
  const rules = settings?.retentionDays ? `保留最近 ${settings.retentionDays} 天` : '按磁盘空间清理';
  $('wizard-policy').textContent = settings ? `每 ${settings.sliceMinutes} 分钟保存一个片段，${rules}。可在「录像存储与设置」更改。` : '添加后可在「录像存储与设置」查看录像目录和循环清理策略。';
}

function renderWizard(step) {
  state.wizardStep = step;
  for (let index = 1; index <= 3; index++) {
    $(`wizard-${index}`).hidden = index !== step;
    const label = $(`step-label-${index}`);
    label.classList.toggle('done',index < step);
    if (index === step) label.setAttribute('aria-current','step');
    else label.removeAttribute('aria-current');
  }
  $('wizard-back').hidden = step === 1;
  const next = $('wizard-next');
  next.textContent = ['','下一步：填入地址','下一步：设置录像','完成并立即观看'][step];
  next.disabled = step === 2 && !(state.wizardProbed && state.wizardProbed === $('wizard-url').value.trim() && $('wizard-name').value.trim());
  if (step === 3) paintWizardStorage();
}

function paintRooms() {
  for (const room of $('rooms').querySelectorAll('[data-room]')) room.setAttribute('aria-pressed',String(room.dataset.room === $('wizard-name').value));
}

function openWizard() {
  $('wizard-name').value = '';
  $('wizard-url').value = '';
  $('wizard-record').checked = state.storage?.current?.kind === 'hdd' && state.storage.current.writable;
  state.wizardProbed = '';
  showProbe('wizard-probe-state','输入地址后检查 NAS 能否连到摄像头。');
  message('wizard-error');
  paintRooms();
  renderWizard(1);
  showDialog('wizard');
  if (!state.storage) void loadStorage({quiet:true});
}

function moveWizard(step) {
  message('wizard-error');
  renderWizard(step);
  if (step === 2) $('wizard-name').focus();
  if (step === 3) $('wizard-record').focus();
}

function finishWizard() {
  const before = new Set(state.cameras.map(camera => camera.id));
  const json = {name:$('wizard-name').value.trim(), hlsUrl:$('wizard-url').value.trim(), recordEnabled:$('wizard-record').checked};
  return pending($('wizard-next'),async () => {
    message('wizard-error');
    try {
      const result = await api('cameras',{method:'POST',json});
      $('wizard').close();
      state.quad = false;
      setView('live');
      await loadCameras({selectId:result.id || result.camera?.id,newCamera:before});
      toast(json.recordEnabled ? '摄像头已添加，自动录像已开启。' : '摄像头已添加。');
    } catch (error) { message('wizard-error',error.message); }
  });
}

async function openEdit(id, control) {
  return pending(control,async () => {
    try {
      const result = await api(cameraPath(id));
      const camera = result.camera ?? result;
      if (!camera?.id || (camera.managed !== true && typeof camera.hlsUrl !== 'string')) throw new Error('无法读取这台摄像头的设置。');
      state.editManaged = camera.managed === true;
      editForm.elements.name.value = camera.name;
      editForm.elements.hlsUrl.value = state.editManaged ? '' : camera.hlsUrl;
      editForm.elements.hlsUrl.disabled = state.editManaged;
      editForm.elements.hlsUrl.required = !state.editManaged;
      editForm.elements.recordEnabled.checked = Boolean(camera.recordEnabled);
      state.editId = camera.id;
      state.editURL = editForm.elements.hlsUrl.value;
      $('edit-managed').hidden = !state.editManaged;
      $('edit-hls-field').hidden = $('edit-probe-row').hidden = state.editManaged;
      $('edit-title').textContent = `编辑 ${camera.name}`;
      showProbe('edit-probe-state');
      message('edit-error');
      showDialog('edit-dialog');
    } catch (error) { toast(error.message); }
  });
}

function saveCamera(event) {
  event.preventDefault();
  const id = state.editId;
  if (!id) return;
  const hlsUrl = editForm.elements.hlsUrl.value.trim();
  const urlChanged = !state.editManaged && hlsUrl !== state.editURL;
  const json = {name:editForm.elements.name.value.trim(), recordEnabled:editForm.elements.recordEnabled.checked};
  if (urlChanged) json.hlsUrl = hlsUrl;
  return pending($('save-camera'),async () => {
    message('edit-error');
    try {
      await api(cameraPath(id),{method:'PATCH',json});
      $('edit-dialog').close();
      if (urlChanged) streamStates.delete(id);
      await loadCameras({force:urlChanged});
      toast('修改已保存。');
    } catch (error) { message('edit-error',error.message); }
  });
}

let confirmAction;
function confirmRemoval(title, detail, action) {
  $('confirm-title').textContent = title;
  $('confirm-detail').textContent = detail;
  message('confirm-error');
  confirmAction = action;
  showDialog('confirm-dialog');
}

function removeCamera() {
  const id = state.editId;
  const name = state.cameras.find(camera => camera.id === id)?.name || '';
  confirmRemoval(`删除通道「${name}」？`,'将停止此通道的直播和录像，已保存的录像与抓拍会保留。',async () => {
    await api(cameraPath(id),{method:'DELETE'});
    $('edit-dialog').close();
    streamStates.delete(id);
    await loadCameras();
    toast('通道已删除。');
  });
}

function diskLabel(disk) {
  if (disk?.kind === 'hdd') return '机械硬盘';
  if (disk?.kind === 'system') return '系统盘';
  return '录像盘';
}

function fillProgress(id, disk) {
  const progress = $(id);
  progress.hidden = !(disk?.totalBytes > 0);
  progress.value = disk?.totalBytes > 0 ? Math.min(100,Math.max(0,disk.usedBytes / disk.totalBytes * 100)) : 0;
}

function renderStorage() {
  const info = state.storage;
  const settings = info?.settings;
  if (!settings) return;
  const current = info.current;
  const label = diskLabel(current);
  $('storage-kind').textContent = label;
  $('current-folder').textContent = settings.recordingsDir;
  $('disk-used').textContent = current ? `已用 ${bytes(current.usedBytes)} / 共 ${bytes(current.totalBytes)}` : '';
  $('disk-free').textContent = current ? `剩余 ${bytes(current.freeBytes)}` : '';
  fillProgress('disk-bar',current);
  message('system-disk-warning', info.warning || (current?.kind === 'system' ? '当前录像目录在系统盘。持续录像建议使用空间更充足的机械硬盘。' : ''));
  $('disk-list').replaceChildren(...(info.disks || []).map(disk => {
    const row = element('li');
    const detail = element('div');
    detail.append(element('strong',undefined,diskLabel(disk)),element('code',undefined,disk.path));
    const free = disk.writable ? `可用 ${bytes(disk.freeBytes)}` : '只读';
    row.append(detail,element('small',undefined,free));
    return row;
  }));
  if (!state.storageDirty) {
    for (const key of ['sliceMinutes','retentionDays','maxTotalGB','minFreeGB']) {
      storageForm.elements[key].value = String(settings[key]);
    }
    storageForm.elements.preferMP4Remux.checked = Boolean(settings.preferMP4Remux);
  }
  $('disk-mini-kind').textContent = `${label} · 录像`;
  $('disk-mini-free').textContent = current ? `${bytes(current.freeBytes)} 可用` : '';
  $('disk-mini-dir').textContent = settings.recordingsDir;
  fillProgress('disk-mini-bar',current);
  $('disk-mini').hidden = false;
  $('storage-settings').hidden = false;
  paintWizardStorage();
}

let storageRequest = 0;
let storageLoads = 0;
async function loadStorage({quiet = false} = {}) {
  if (quiet && storageLoads) return;
  const request = ++storageRequest;
  storageLoads++;
  if (!quiet && !state.storage) message('storage-status','正在读取录像目录和磁盘容量…');
  try {
    const data = await api('storage');
    if (request !== storageRequest) return;
    if (!data.settings) throw new Error('无法读取录像存储设置。');
    state.storage = data;
    renderStorage();
    message('storage-status');
  } catch (error) {
    if (!quiet && request === storageRequest) message('storage-status',error.message);
  } finally { storageLoads--; }
}

function saveStorage(event) {
  event.preventDefault();
  const settings = {};
  for (const key of ['sliceMinutes','retentionDays','maxTotalGB','minFreeGB']) settings[key] = Number(storageForm.elements[key].value);
  settings.preferMP4Remux = storageForm.elements.preferMP4Remux.checked;
  return pending($('save-policy'),async () => {
    try {
      await api('storage',{method:'PATCH',json:settings});
      state.storageDirty = false;
      await loadStorage();
      toast('录像策略已保存。');
    } catch (error) { message('storage-status',error.message); }
  });
}

function diskForPath(path) {
  const disks = state.storage?.disks || [];
  return disks.filter(disk => path === disk.path || path.startsWith(`${disk.path.replace(/\/$/,'')}/`))
    .sort((left,right) => right.path.length - left.path.length)[0];
}

let browseRequest = 0;
async function browse(path = '') {
  const request = ++browseRequest;
  const list = $('folder-list');
  state.directory = null;
  message('folder-error');
  $('browse-here').textContent = '正在读取安全目录…';
  $('choose-folder').disabled = true;
  $('browse-up').hidden = true;
  $('mkdir-form').hidden = true;
  $('folder-warning').hidden = true;
  try {
    const result = await api(`storage/browse?${new URLSearchParams({path})}`);
    if (request !== browseRequest || !$('folder-dialog').open) return;
    if (typeof result.path !== 'string') throw new Error('无法读取这个目录。');
    const current = result.path;
    const matching = diskForPath(current);
    const currentDisk = matching || (current === state.storage?.settings?.recordingsDir ? state.storage.current : null);
    state.directory = result;
    $('browse-here').textContent = current ? `${current}${currentDisk ? ` · ${bytes(currentDisk.freeBytes)} 可用` : ''}` : '请选择允许访问的录像盘。';
    $('browse-up').hidden = !current;
    $('browse-up').textContent = result.parent ? '↑ 返回上一级' : '↑ 返回录像盘列表';
    $('choose-folder').disabled = !current || currentDisk?.writable === false;
    $('mkdir-form').hidden = !current || currentDisk?.writable === false;
    $('folder-warning').hidden = !current || currentDisk?.kind !== 'system';
    const directories = result.folders?.length || current ? (result.folders || []) : (result.disks || []).filter(disk => disk.writable).map(disk => ({path:disk.path,name:disk.path}));
    const rows = directories.map(folder => {
      const disk = current ? null : diskForPath(folder.path);
      const row = button('folder-row',undefined,() => void browse(folder.path));
      row.append(element('span',undefined,folder.name),element('small',undefined,disk ? `${diskLabel(disk)} · ${bytes(disk.freeBytes)} 可用` : '打开 ›'));
      return row;
    });
    if (!rows.length) rows.push(element('p','notice',current ? '此目录没有子文件夹。' : '没有可访问的录像盘。'));
    list.replaceChildren(...rows);
  } catch (error) {
    if (request !== browseRequest) return;
    $('browse-here').textContent = '无法读取目录';
    list.replaceChildren(button('btn','返回录像盘列表',() => void browse()));
    message('folder-error',error.message);
  }
}

function openFolder() {
  $('folder-name').value = '';
  $('folder-list').replaceChildren();
  showDialog('folder-dialog');
  void browse();
}

function createDirectory(event) {
  event.preventDefault();
  const path = state.directory?.path;
  const name = $('folder-name').value.trim();
  if (!path || !name) return;
  return pending(event.submitter || $('mkdir-form').querySelector('button'),async () => {
    try {
      const created = await api('storage/mkdir',{method:'POST',json:{path,name}});
      $('folder-name').value = '';
      await browse(created.path || path);
    } catch (error) { message('folder-error',error.message); }
  });
}

function chooseDirectory() {
  const recordingsDir = state.directory?.path;
  if (!recordingsDir) return;
  return pending($('choose-folder'),async () => {
    try {
      await api('storage',{method:'PATCH',json:{recordingsDir}});
      $('folder-dialog').close();
      await loadStorage();
      toast('已切换录像目录。');
    } catch (error) { message('folder-error',error.message); }
  });
}

function renderChips(id, items, value, action) {
  const row = $(id);
  const encoded = JSON.stringify(items);
  if (row.dataset.entries !== encoded) {
    row.dataset.entries = encoded;
    row.replaceChildren(...items.map(([key,label]) => {
      const chip = button('chip',label,() => action(key));
      chip.dataset.value = key;
      return chip;
    }));
  }
  for (const chip of row.children) chip.setAttribute('aria-pressed',String(chip.dataset.value === value));
}

function dateOptions(dates) {
  const today = localDate();
  const yesterday = localDate(-1);
  const history = [...new Set(dates)].filter(date => /^\d{4}-\d{2}-\d{2}$/.test(date) && date !== today && date !== yesterday).sort().reverse();
  return [['','全部日期'],[today,'今天'],[yesterday,'昨天'],...history.map(date => [date,readableDate(`${date}T00:00:00`,datePrinter,date)])];
}

function renderFilters(data) {
  const cameras = new Map(state.cameras.map(camera => [camera.id,camera.name]));
  for (const camera of data.cameras || []) {
    if (camera.id && camera.name && !cameras.has(camera.id)) cameras.set(camera.id,camera.name);
  }
  renderChips('camera-filter',[['','全部'],...cameras],state.filter.cameraId,cameraId => changeFilter({cameraId}));
  renderChips('date-filter',dateOptions(data.dates || []),state.filter.date,date => changeFilter({date}));
  for (const type of $('type-filter').children) type.setAttribute('aria-pressed',String(type.dataset.mediaType === state.filter.type));
}

function changeFilter(fields) {
  Object.assign(state.filter,{page:1},fields);
  if (state.library) renderFilters(state.library);
  void loadLibrary();
}

const recordingPath = id => `recordings/${encodeURIComponent(id)}`;
const fileUrl = (id, download = false) => `./api/${recordingPath(id)}/file${download ? '?download=1' : ''}`;
const isPicture = item => item.type === 'snapshot' || item.format === 'jpg';

function clipTitle(item) {
  const camera = item.cameraName || state.cameras.find(value => value.id === item.cameraId)?.name || '摄像头';
  const from = readableDate(item.startAt,timePrinter);
  const to = readableDate(item.endAt,timePrinter);
  return [camera, from && to && to !== from ? `${from}–${to}` : from].filter(Boolean).join(' · ');
}

function recordingCard(item) {
  const picture = isPicture(item);
  const title = clipTitle(item);
  const card = element('article','rec-card');
  const poster = button('rec-poster',undefined,() => openPlayback(item));
  poster.setAttribute('aria-label',`${picture ? '查看' : '播放'} ${title}`);
  if (picture) {
    const image = element('img');
    image.alt = '';
    image.loading = 'lazy';
    image.decoding = 'async';
    image.src = fileUrl(item.id);
    image.addEventListener('error',() => image.remove(),{once:true});
    poster.append(image);
  }
  const mark = element('span','play-mark');
  mark.append(icon(picture ? 'M3 4h18v16H3zM6 16l4-4 3 3 2-2 3 3' : 'm7 5 13 7-13 7z'));
  poster.append(mark,element('span','rec-format',String(item.format || '').toUpperCase()));
  if (!picture && Number.isFinite(item.durationSeconds)) poster.append(element('span','rec-duration tnum',duration(item.durationSeconds)));
  const info = element('div','rec-info');
  const date = readableDate(item.startAt,fullDate);
  const source = item.source === 'automatic' ? '自动录像' : item.source === 'manual' ? '手动录像' : '';
  info.append(element('h3',undefined,title),element('small',undefined,[date,bytes(item.sizeBytes),picture ? '' : source].filter(Boolean).join(' · ')));
  const controls = element('div','spread wrap-row');
  const play = button('btn primary sm',picture ? '查看' : '播放',() => openPlayback(item));
  const download = element('a','btn soft sm','下载');
  download.href = fileUrl(item.id,true);
  download.download = '';
  const remove = button('btn ghost sm','删除',() => {
    confirmRemoval(`删除${picture ? '抓拍' : '录像'}？`,`将从 NAS 永久删除「${title}」。`,async () => {
      await api(recordingPath(item.id),{method:'DELETE'});
      const count = state.library?.recordings?.length || 0;
      if (count <= 1 && state.filter.page > 1) state.filter.page--;
      await loadLibrary();
      toast(picture ? '抓拍已删除。' : '录像已删除。');
    });
  });
  const secondary = element('div','control-row');
  secondary.append(download,remove);
  controls.append(play,secondary);
  info.append(controls);
  card.append(poster,info);
  return card;
}

let libraryRequest = 0;
async function loadLibrary() {
  const request = ++libraryRequest;
  const {cameraId,date,type,page} = state.filter;
  const query = new URLSearchParams({cameraId,date,type,page:String(page)});
  renderFilters(state.library || {});
  message('recordings-status','正在读取文件…');
  $('recordings-grid').replaceChildren();
  $('recordings-pagination').hidden = true;
  try {
    const data = await api(`recordings?${query}`);
    if (request !== libraryRequest) return;
    if (!Array.isArray(data.recordings)) throw new Error('无法读取录像列表。');
    state.library = data;
    state.filter.page = data.page || page;
    renderFilters(data);
    $('recordings-grid').replaceChildren(...data.recordings.map(recordingCard));
    const empty = type === 'snapshot' ? '没有符合筛选条件的抓拍。' : '没有符合筛选条件的录像。正在录制的片段会在保存后出现。';
    message('recordings-status',data.recordings.length ? '' : empty);
    $('recordings-pagination').hidden = !(state.filter.page > 1 || data.hasMore);
    $('previous-page').disabled = state.filter.page <= 1;
    $('next-page').disabled = !data.hasMore;
    $('page-label').textContent = `第 ${state.filter.page} 页${Number.isFinite(data.total) ? ` · 共 ${data.total} 条` : ''}`;
  } catch (error) {
    if (request === libraryRequest) message('recordings-status',error.message);
  }
}

let playback;
function closePlayback() {
  playback?.destroy();
  playback = null;
  $('recording-photo').removeAttribute('src');
}

function openPlayback(item) {
  closePlayback();
  const picture = isPicture(item);
  $('play-title').textContent = clipTitle(item);
  $('play-path').textContent = item.path || '';
  $('play-path-row').hidden = !item.path;
  $('play-download').href = fileUrl(item.id,true);
  $('play-download').download = '';
  $('speed-options').hidden = picture;
  for (const speed of $('speed-options').children) speed.setAttribute('aria-pressed',String(speed.dataset.speed === '1'));
  $('recording-photo').hidden = !picture;
  playbackVideo.hidden = picture;
  playbackVideo.playbackRate = 1;
  message('play-error');
  showDialog('play-dialog');
  if (picture) {
    $('recording-photo').alt = clipTitle(item);
    $('recording-photo').src = fileUrl(item.id);
    return;
  }
  const ts = item.format === 'ts';
  const source = ts ? `./api/${recordingPath(item.id)}/vod.m3u8` : fileUrl(item.id);
  playback = streamPlayback(playbackVideo,source,{mode:ts ? 'hls' : 'file', stateChange(status, reason) {
    if (status === 'error') message('play-error',reason || '浏览器无法播放这个片段，可以下载到本机播放器打开。');
  }});
}

const xiaomiPath = 'setup/xiaomi';
const appRootURL = new URL('./',location.href);
const xiaomiProviderPath = new URL('xiaomi-provider/',appRootURL).pathname;
const xiaomiResume = `camera-viewer-xiaomi:${appRootURL.pathname}`;
const maxXiaomiSelection = 5;
const xiaomiPhases = {
  checking: ['正在检查服务', 'brand'],
  available: ['准备小米接入服务', 'brand', '安装并启动'],
  installing: ['正在安装接入服务', 'brand'],
  starting: ['正在启动接入服务', 'brand'],
  ready: ['接入服务已就绪', 'ok'],
  unavailable: ['这台 NAS 暂时无法自动连接小米摄像头', 'warn'],
  error: ['接入服务暂不可用', 'warn', '重试'],
};
const xiaomi = {generation:0, phase:'checking', selected:new Set(), items:[], poll:0, checking:false};
const xiaomiDialog = $('xiaomi-dialog');
const xiaomiPollError = '暂时无法读取安装进度，正在重试。';
const busyXiaomi = () => ['installing','starting'].includes(xiaomi.phase);

function localSetupURL(value) {
  if (typeof value !== 'string' || !value || value.length > 2048 || /[\s\\\u0000-\u001f\u007f]/.test(value)) return '';
  try {
    const url = new URL(value,appRootURL);
    if (url.origin !== appRootURL.origin || !['http:','https:'].includes(url.protocol) || url.username || url.password ||
        url.pathname !== xiaomiProviderPath || url.search || url.hash) return '';
    return url.href;
  } catch { return ''; }
}

function paintXiaomiStep() {
  const step = xiaomi.phase === 'ready' ? (xiaomi.items.length ? 3 : 2) : 1;
  Array.from($('xiaomi-steps').children).forEach((label,index) => {
    label.classList.toggle('done',index < step - 1);
    if (index === step - 1) label.setAttribute('aria-current','step');
    else label.removeAttribute('aria-current');
  });
}

function paintXiaomiSelection() {
  const count = xiaomi.selected.size;
  const action = $('xiaomi-import');
  const testing = action.hasAttribute('aria-busy');
  const working = testing || $('xiaomi-sync').hasAttribute('aria-busy');
  action.hidden = xiaomi.phase !== 'ready' || !xiaomi.items.some(item => !item.added);
  action.disabled = !count || working;
  action.textContent = testing ? '正在测流，最多约两分钟' : count ? `添加所选（${count}）` : '添加所选';
  for (const choice of $('xiaomi-list').querySelectorAll('input')) {
    choice.disabled = working || choice.dataset.added === 'true' || (!choice.checked && count >= maxXiaomiSelection);
  }
}

function paintXiaomiStatus(data) {
  xiaomi.phase = Object.hasOwn(xiaomiPhases,data?.phase) ? data.phase : 'error';
  xiaomi.retryCheck = Boolean(data?.retryCheck);
  const [heading,tone,action] = xiaomiPhases[xiaomi.phase];
  $('xiaomi-status').className = `xiaomi-status notice ${tone}`;
  $('xiaomi-phase').textContent = heading;
  $('xiaomi-description').textContent = typeof data?.message === 'string' ? data.message : '';
  $('xiaomi-progress').hidden = !busyXiaomi();
  $('xiaomi-start').hidden = !action;
  $('xiaomi-start').textContent = xiaomi.retryCheck ? '重新检查' : action || '安装并启动';
  const isReady = xiaomi.phase === 'ready';
  const setup = isReady ? localSetupURL(data.setupUrl) : '';
  const link = $('xiaomi-provider');
  if (setup && window.isSecureContext) link.href = setup;
  else link.removeAttribute('href');
  link.hidden = !setup || !window.isSecureContext;
  $('xiaomi-auth').hidden = !isReady;
  $('xiaomi-auth-help').textContent = !window.isSecureContext
    ? '电脑可以授权，请用 NAS 的 HTTPS 地址打开本应用。手机也可通过迅雷私有云入口授权。当前 HTTP 页面可更新已授权的设备列表。'
    : setup
      ? '可以在当前电脑或手机上登录绑定设备的米家账号，再选择摄像头。'
      : '暂未取得授权入口。如已完成授权，可更新设备列表。';
  $('xiaomi-devices').hidden = !isReady;
  paintXiaomiStep();
  paintXiaomiSelection();
}

function renderXiaomiDevices() {
  const nodes = xiaomi.items.map(camera => {
    const item = element('li');
    const row = element('label','xiaomi-device');
    const choice = element('input');
    choice.type = 'checkbox';
    choice.checked = camera.added || xiaomi.selected.has(camera.id);
    choice.dataset.added = String(Boolean(camera.added));
    choice.addEventListener('change',() => {
      if (choice.checked) xiaomi.selected.add(camera.id);
      else xiaomi.selected.delete(camera.id);
      paintXiaomiSelection();
    });
    const label = element('div');
    const status = element('small',undefined,camera.added ? '已添加' : camera.online === true ? '在线' : camera.online === false ? '离线' : '状态待确认');
    status.dataset.online = String(camera.online === true && !camera.added);
    label.append(element('h4',undefined,camera.name),status);
    row.append(choice,label);
    item.append(row);
    return item;
  });
  $('xiaomi-list').replaceChildren(...nodes);
  paintXiaomiSelection();
  paintXiaomiStep();
}

async function syncXiaomi() {
  if (xiaomi.phase !== 'ready' || !xiaomiDialog.open) return;
  const generation = xiaomi.generation;
  return pending($('xiaomi-sync'),async () => {
    paintXiaomiSelection();
    message('xiaomi-device-status','正在读取米家摄像头…');
    message('xiaomi-error');
    try {
      const data = await api(`${xiaomiPath}/devices`);
      if (generation !== xiaomi.generation || !xiaomiDialog.open) return;
      if (!Array.isArray(data.items)) throw new Error('无法读取设备列表，请稍后重试。');
      xiaomi.items = data.items.filter(item => typeof item?.id === 'string' && item.id && typeof item.name === 'string' && item.name);
      const selectable = new Set(xiaomi.items.filter(item => !item.added).map(item => item.id));
      xiaomi.selected = new Set([...xiaomi.selected].filter(id => selectable.has(id)));
      renderXiaomiDevices();
      message('xiaomi-device-status',selectable.size > maxXiaomiSelection ? '每次最多添加 5 路。' : selectable.size ? '' : xiaomi.items.length ? '这些摄像头已添加。' : '暂未找到摄像头。请完成米家授权，再更新设备列表。');
    } catch (error) {
      if (generation !== xiaomi.generation || !xiaomiDialog.open) return;
      message('xiaomi-device-status',error.message);
    }
  })?.then(paintXiaomiSelection);
}

function queueXiaomiStatus() {
  clearTimeout(xiaomi.poll);
  if (xiaomiDialog.open && !document.hidden && busyXiaomi()) {
    xiaomi.poll = setTimeout(() => void checkXiaomiStatus(),2400);
  }
}

async function checkXiaomiStatus({sync = false} = {}) {
  if (!xiaomiDialog.open || xiaomi.checking || document.hidden) return;
  const generation = xiaomi.generation;
  xiaomi.checking = true;
  try {
    const data = await api(xiaomiPath);
    if (generation !== xiaomi.generation || !xiaomiDialog.open) return;
    if ($('xiaomi-error').textContent === xiaomiPollError) message('xiaomi-error');
    const wasReady = xiaomi.phase === 'ready';
    if (!(xiaomi.starting && data.phase === 'available')) paintXiaomiStatus(data);
    if (xiaomi.phase === 'ready' && (sync || !wasReady)) void syncXiaomi();
  } catch (error) {
    if (generation !== xiaomi.generation || !xiaomiDialog.open) return;
    if (busyXiaomi()) message('xiaomi-error',xiaomiPollError);
    else paintXiaomiStatus({phase:'error',message:error.message,retryCheck:true});
  } finally {
    if (generation === xiaomi.generation) {
      xiaomi.checking = false;
      queueXiaomiStatus();
    }
  }
}

function openXiaomi() {
  if (xiaomiDialog.open) return;
  xiaomi.generation++;
  xiaomi.checking = xiaomi.starting = false;
  xiaomi.items = [];
  xiaomi.selected.clear();
  message('xiaomi-error');
  message('xiaomi-device-status');
  paintXiaomiStatus({phase:'checking'});
  renderXiaomiDevices();
  updateXiaomiPhoneLink();
  showDialog('xiaomi-dialog');
  void checkXiaomiStatus();
}

function startXiaomi() {
  if (xiaomi.retryCheck) return pending($('xiaomi-start'),() => checkXiaomiStatus({sync:true}));
  const generation = xiaomi.generation;
  return pending($('xiaomi-start'),async () => {
    xiaomi.starting = true;
    message('xiaomi-error');
    paintXiaomiStatus({phase:'installing',message:'NAS 正在准备接入服务。可以关闭窗口，稍后回来查看进度。'});
    queueXiaomiStatus();
    try {
      const data = await api(xiaomiPath,{method:'POST',json:{}});
      if (generation !== xiaomi.generation || !xiaomiDialog.open) return;
      if (data.phase) {
        const wasReady = xiaomi.phase === 'ready';
        paintXiaomiStatus(data);
        if (xiaomi.phase === 'ready' && !wasReady) void syncXiaomi();
      } else void checkXiaomiStatus();
    } catch (error) {
      if (generation === xiaomi.generation && xiaomiDialog.open) paintXiaomiStatus({phase:'error',message:error.message});
    } finally {
      if (generation === xiaomi.generation) {
        xiaomi.starting = false;
        queueXiaomiStatus();
      }
    }
  });
}

function importXiaomi() {
  const ids = [...xiaomi.selected];
  const generation = xiaomi.generation;
  if (!ids.length || xiaomi.phase !== 'ready') return;
  const before = new Set(state.cameras.map(camera => camera.id));
  return pending($('xiaomi-import'),async () => {
    paintXiaomiSelection();
    message('xiaomi-error');
    try {
      const result = await api(`${xiaomiPath}/devices`,{method:'POST',json:{ids},timeout:110000});
      if (generation !== xiaomi.generation || !xiaomiDialog.open) return;
      if (!Number.isInteger(result.added) || result.added < 0) throw new Error('无法确认添加结果，请更新设备列表后重试。');
      if (result.failed > 0) {
        if (result.added) await loadCameras({newCamera:before});
        await syncXiaomi();
        if (generation === xiaomi.generation && xiaomiDialog.open) message('xiaomi-error',`已添加 ${result.added} 路，${result.failed} 路暂时未连通。请重试剩余摄像头。`);
        return;
      }
      if (!result.added) {
        await syncXiaomi();
        message('xiaomi-error','没有新增摄像头，请核对列表中的添加状态。');
        return;
      }
      xiaomiDialog.close();
      state.quad = false;
      setView('live');
      await loadCameras({newCamera:before});
      toast(result.compatibility ? '摄像头已添加。兼容模式下仅有画面。' : `已添加 ${result.added} 路小米摄像头。`);
    } catch (error) {
      if (generation === xiaomi.generation && xiaomiDialog.open) {
        const code = /^xiaomi_[a-z_]{4,40}$/.test(error.code || '') ? `（${error.code}）` : '';
        message('xiaomi-error',error.message + code);
      }
    }
  })?.then(paintXiaomiSelection);
}

function updateXiaomiPhoneLink() {
  const host = appRootURL.hostname.replace(/^\[|\]$|\.$/g,'').toLowerCase();
  const link = $('xiaomi-phone-link');
  const phone = $('xiaomi-phone');
  const local = /(?:^|\.)localhost$|^127\.|^0\.0\.0\.0$|^::(?:1|$)|^::ffff:7f/i.test(host);
  phone.hidden = !host || local || compact.matches;
  if (phone.hidden) return;
  const url = new URL(appRootURL.href);
  url.username = url.password = '';
  url.search = '?setup=xiaomi';
  url.hash = '';
  link.href = url.href;
  if (phone.open) void drawXiaomiQR();
}

async function drawXiaomiQR() {
  const phone = $('xiaomi-phone');
  const canvas = $('xiaomi-qr');
  const address = $('xiaomi-phone-link').href;
  if (!phone.open || phone.hidden || canvas.dataset.address === address) return;
  try {
    const {default: generator} = await import(new URL('assets/qrcodegen.js',appRootURL).href);
    const qr = generator.QrCode.encodeText(address,generator.QrCode.Ecc.MEDIUM);
    const unit = 4;
    canvas.width = canvas.height = (qr.size + 8) * unit;
    const image = canvas.getContext('2d');
    image.fillStyle = '#fff';
    image.fillRect(0,0,canvas.width,canvas.height);
    image.fillStyle = '#000';
    for (let y = 0; y < qr.size; y++) {
      for (let x = 0; x < qr.size; x++) {
        if (qr.getModule(x,y)) image.fillRect((x + 4) * unit,(y + 4) * unit,unit,unit);
      }
    }
    canvas.dataset.address = address;
    canvas.hidden = false;
  } catch { canvas.hidden = true; }
}

function restoreXiaomiAfterAuth() {
  const url = new URL(location.href);
  const setup = url.searchParams.getAll('setup');
  const scan = setup.length === 1 && setup[0] === 'xiaomi';
  const cameras = url.searchParams.getAll('camera');
  const managedCamera = cameras.length === 1 && /^(?:xiaomi|go2rtc)-[a-f0-9]{24}$/.test(cameras[0]) ? cameras[0] : '';
  let resume = false;
  try {
    const expiry = Number(sessionStorage.getItem(xiaomiResume));
    sessionStorage.removeItem(xiaomiResume);
    resume = expiry > Date.now();
  } catch { /* Direct link remains usable. */ }
  if (!scan && !resume && !managedCamera) return;
  if (scan || managedCamera) {
    url.searchParams.delete('setup');
    if (managedCamera) url.searchParams.delete('camera');
    history.replaceState(history.state,'',url.href);
  }
  if (managedCamera) {
    if (xiaomiDialog.open) xiaomiDialog.close();
    state.quad = false;
    setView('live');
    void loadCameras({selectId:managedCamera});
    return;
  }
  if (xiaomiDialog.open) void checkXiaomiStatus({sync:true});
  else openXiaomi();
}

function bind(id, event, handler) { $(id).addEventListener(event,handler); }

for (const nav of document.querySelectorAll('[data-view]')) nav.addEventListener('click',() => setView(nav.dataset.view));
for (const add of document.querySelectorAll('[data-add]')) add.addEventListener('click',openWizard);
for (const connect of document.querySelectorAll('[data-xiaomi]')) connect.addEventListener('click',openXiaomi);
for (const close of document.querySelectorAll('[data-close]')) close.addEventListener('click',() => close.closest('dialog').close());
listenChange(compact,() => refreshFeeds());
listenChange(compact,() => { if (xiaomiDialog.open) updateXiaomiPhoneLink(); });
listenChange(palette,setTheme);
bind('theme-toggle','click',() => {
  const next = document.documentElement.dataset.theme === 'dark' ? 'light' : 'dark';
  try { localStorage.setItem('camera-viewer-theme',next); } catch {
    document.documentElement.dataset.theme = next;
    $('theme-toggle').setAttribute('aria-pressed',String(next === 'dark'));
    return;
  }
  setTheme();
});
bind('refresh-cameras','click',() => void loadCameras());
bind('xiaomi-start','click',startXiaomi);
bind('xiaomi-sync','click',syncXiaomi);
bind('xiaomi-import','click',importXiaomi);
bind('xiaomi-manual','click',() => { xiaomiDialog.close(); openWizard(); });
bind('xiaomi-provider','click',() => {
  try { sessionStorage.setItem(xiaomiResume,String(Date.now() + 30 * 60 * 1000)); } catch { /* Dialog can also be reopened manually. */ }
});
bind('xiaomi-dialog','close',() => { xiaomi.generation++; clearTimeout(xiaomi.poll); });
bind('xiaomi-phone','toggle',drawXiaomiQR);
window.addEventListener('pageshow',restoreXiaomiAfterAuth);
document.addEventListener('visibilitychange',() => {
  clearTimeout(xiaomi.poll);
  if (!document.hidden && xiaomiDialog.open && (busyXiaomi() || xiaomi.phase === 'checking')) void checkXiaomiStatus();
});
bind('grid-mode','click',() => { state.quad = !state.quad; refreshFeeds(); });
bind('reconnect','click',() => refreshFeeds(true));
bind('record-toggle','click',() => pending($('record-toggle'),toggleRecording));
bind('snapshot','click',() => void pending($('snapshot'),takeSnapshot)?.then(paintLiveControls));
bind('mute-toggle','click',() => {
  state.muted = !state.muted;
  const video = feeds.get(state.cameraId)?.video;
  if (video) video.muted = state.muted;
  paintLiveControls();
});
bind('fullscreen','click',enterFullscreen);
bind('camera-recordings','click',() => {
  Object.assign(state.filter,{cameraId:state.cameraId,type:'video',page:1});
  setView('recordings');
});
bind('refresh-recordings','click',() => void loadLibrary());
bind('type-filter','click',event => {
  const type = event.target.closest('[data-media-type]')?.dataset.mediaType;
  if (type && state.filter.type !== type) changeFilter({type});
});
bind('previous-page','click',() => changeFilter({page:state.filter.page - 1}));
bind('next-page','click',() => changeFilter({page:state.filter.page + 1}));
bind('play-dialog','close',closePlayback);
bind('recording-photo','error',() => {
  if ($('recording-photo').hasAttribute('src')) message('play-error','无法加载这张抓拍。文件可能已被删除。');
});
bind('speed-options','click',event => {
  const selected = event.target.closest('[data-speed]');
  if (!selected) return;
  playbackVideo.playbackRate = Number(selected.dataset.speed);
  for (const speed of $('speed-options').children) speed.setAttribute('aria-pressed',String(speed === selected));
});
bind('rooms','click',event => {
  const room = event.target.closest('[data-room]');
  if (!room) return;
  $('wizard-name').value = room.dataset.room;
  paintRooms();
  renderWizard(2);
});
bind('wizard-name','input',() => { paintRooms(); renderWizard(2); });
bind('wizard-url','input',() => {
  state.wizardProbed = '';
  showProbe('wizard-probe-state','地址已修改，请重新测试。');
  renderWizard(2);
});
bind('wizard-probe','click',() => pending($('wizard-probe'),() => probeAddress($('wizard-url'),'wizard-probe-state',url => {
  if (!$('wizard').open || state.wizardStep !== 2) return;
  state.wizardProbed = url;
  renderWizard(2);
})));
bind('wizard-next','click',() => {
  if (state.wizardStep === 1) moveWizard(2);
  else if (state.wizardStep === 2) moveWizard(3);
  else void finishWizard();
});
bind('wizard-back','click',() => {
  if (!$('wizard-next').hasAttribute('aria-busy')) moveWizard(state.wizardStep - 1);
});
bind('wizard','close',() => { $('wizard-url').value = ''; state.wizardProbed = ''; });
bind('wizard-choose-folder','click',openFolder);
bind('edit-form','submit',saveCamera);
bind('edit-dialog','close',() => {
  editForm.reset();
  state.editId = '';
  state.editURL = '';
  state.editManaged = false;
});
bind('edit-probe','click',() => pending($('edit-probe'),() => probeAddress(editForm.elements.hlsUrl,'edit-probe-state',() => {})));
editForm.elements.hlsUrl.addEventListener('input',() => showProbe('edit-probe-state'));
bind('remove-camera','click',removeCamera);
bind('confirm-action','click',() => pending($('confirm-action'),async () => {
  if (!confirmAction) return;
  message('confirm-error');
  try {
    await confirmAction();
    $('confirm-dialog').close();
  } catch (error) { message('confirm-error',error.message); }
}));
bind('confirm-dialog','close',() => { confirmAction = null; });
bind('refresh-storage','click',() => void loadStorage());
bind('storage-form','input',() => { state.storageDirty = true; });
bind('storage-form','submit',saveStorage);
bind('change-folder','click',openFolder);
bind('browse-up','click',() => void browse(state.directory?.parent || ''));
bind('mkdir-form','submit',createDirectory);
bind('choose-folder','click',chooseDirectory);

setTheme();
void loadCameras();
void loadStorage({quiet:true});
setInterval(paintRecordTimers,1000);
setInterval(() => {
  if (!document.hidden && state.view === 'live') void loadCameras({quiet:true});
},6500);
setInterval(() => {
  if (!document.hidden && state.view !== 'recordings') void loadStorage({quiet:true});
},30000);
