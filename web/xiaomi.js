const byId = id => document.getElementById(id);
const widget = byId('provider-widget');
const status = byId('provider-status');
const live = byId('provider-live');
const setupPath = '../api/setup/xiaomi';
const form = byId('xiaomi-login-form');
const devices = byId('xiaomi-authorized-devices');
let challenge = null;
let owner = '';

async function callSetup(suffix, input) {
  const init = { credentials: 'same-origin' };
  if (input !== undefined) {
    init.method = 'POST';
    init.headers = { 'Content-Type': 'application/json', 'X-Xiaomi-Setup': owner };
    init.body = JSON.stringify(input);
  }
  const response = await fetch(setupPath + suffix, init);
  let result;
  try { result = await response.json(); }
  catch { throw new Error('授权服务暂时不可用，请返回应用后重试。'); }
  if (!response.ok) {
    const code = /^xiaomi_[a-z_]{4,40}$/.test(result.code || '') ? '（' + result.code + '）' : '';
    throw new Error((result.message || '操作未完成，请稍后重试。') + code);
  }
  return result;
}

function setChallenge(value) {
  challenge = value;
  const credentials = byId('xiaomi-credentials');
  const verification = byId('xiaomi-challenge');
  const image = byId('xiaomi-captcha');
  credentials.hidden = credentials.disabled = Boolean(value);
  verification.hidden = verification.disabled = !value;
  byId('xiaomi-restart').hidden = !value;
  byId('xiaomi-authorize').textContent = value ? '确认验证码' : '登录并授权';
  form.elements.code.value = '';
  image.hidden = true;
  image.removeAttribute('src');
  if (!value) return;
  form.elements.code.inputMode = value.phase === 'verify' ? 'numeric' : 'text';
  if (value.phase === 'captcha') {
    byId('xiaomi-code-label').textContent = '图形验证码';
    const data = String(value.captcha || '');
    const mime = value.captchaType;
    if (['image/png','image/jpeg','image/gif'].includes(mime) && data.length <= 350000 && /^[a-zA-Z0-9+/]+={0,2}$/.test(data)) {
      image.src = 'data:' + mime + ';base64,' + data;
      image.hidden = false;
    }
    byId('xiaomi-code-hint').textContent = '输入图中的字符后继续。';
  } else {
    byId('xiaomi-code-label').textContent = '短信或邮件验证码';
    const target = [value.maskedPhone, value.maskedEmail].filter(Boolean).join(' 或 ');
    byId('xiaomi-code-hint').textContent = target ? '请查看 ' + target + ' 收到的验证码。' : '请查看小米发送的短信或邮件。';
  }
  form.elements.code.focus();
}

function showLive(cameraId) {
  if (!/^(?:xiaomi|go2rtc)-[a-f0-9]{24}$/.test(cameraId || '')) return;
  const url = new URL('../', location.href);
  url.searchParams.set('camera', cameraId);
  live.href = url.href;
  live.hidden = false;
}

async function loadDevices({showEmpty = false} = {}) {
  const result = await callSetup('/devices');
  if (!Array.isArray(result.items)) throw new Error('暂时无法读取米家设备。');
  if (!result.items.length && !showEmpty) return;
  devices.hidden = false;
  form.hidden = true;
  const list = byId('xiaomi-camera-list');
  list.replaceChildren();
  for (const item of result.items) {
    if (!/^go2rtc-[a-f0-9]{24}$/.test(item.id) || typeof item.name !== 'string') continue;
    const row = document.createElement('li');
    const name = document.createElement('span');
    name.textContent = item.name;
    const action = document.createElement('button');
    action.type = 'button';
    action.textContent = item.added ? '查看直播' : '添加并测流';
    action.setAttribute('aria-label', action.textContent + '：' + item.name);
    action.onclick = async () => {
      if (item.added) {
        showLive(item.id);
        location.href = live.href;
        return;
      }
      action.disabled = true;
      status.textContent = '正在读取“' + item.name + '”的画面，首次连接最多需要约两分钟。';
      try {
        const result = await callSetup('/devices', { ids: [item.id] });
        if (!result.cameraId) throw new Error('尚未确认画面，请重试。');
        showLive(result.cameraId);
        status.textContent = result.compatibility ? '“' + item.name + '”已添加，兼容模式下仅有画面。' : '“' + item.name + '”已添加。';
        await loadDevices({showEmpty:true});
      } catch (error) { status.textContent = error.message; }
      finally { action.disabled = false; }
    };
    row.append(name, action);
    list.append(row);
  }
  if (!list.childElementCount) status.textContent = '暂未找到摄像头。请确认米家账号和地区正确，再刷新设备。';
}

async function init() {
  if (!window.isSecureContext) {
    status.textContent = '电脑可通过 NAS 的 HTTPS 地址打开授权页。手机也可使用迅雷私有云入口。';
    return;
  }
  const setup = await callSetup('');
  if (setup.provider !== 'go2rtc') {
    const target = new URL('./proc/xiaomi/', location.href);
    target.searchParams.set('parent_origin', location.origin);
    widget.src = target.href;
    widget.hidden = false;
    return;
  }
  const generated = Array.from(crypto.getRandomValues(new Uint8Array(24)), byte => byte.toString(16).padStart(2,'0')).join('');
  const key = 'xiaomi-setup-tab:' + location.pathname;
  owner = generated;
  try {
    const previous = sessionStorage.getItem(key);
    if (/^[a-f0-9]{48}$/.test(previous || '')) owner = previous;
    else sessionStorage.setItem(key, owner);
  } catch { /* Authorization can still finish in the current page. */ }
  byId('native-xiaomi').hidden = false;
  try { await loadDevices(); }
  catch (error) { status.textContent = error.message; }
}

form.addEventListener('submit', async event => {
  event.preventDefault();
  const submit = byId('xiaomi-authorize');
  if (submit.disabled) return;
  submit.disabled = true;
  status.textContent = '正在等待小米授权…';
  const fields = form.elements;
  const input = challenge
    ? {challengeId:challenge.challengeId, [challenge.phase === 'captcha' ? 'captcha' : 'verify']:fields.code.value.trim()}
    : {username:fields.username.value.trim(), password:fields.password.value, region:fields.region.value};
  fields.password.value = '';
  try {
    const result = await callSetup('/authorize', input);
    status.textContent = '';
    if (result.phase === 'authorized') {
      setChallenge(null);
      await loadDevices({showEmpty:true});
    } else if (['captcha','verify'].includes(result.phase) && result.challengeId) {
      setChallenge(result);
    } else throw new Error('无法识别小米授权状态，请重试。');
  } catch (error) { status.textContent = error.message; }
  finally { submit.disabled = false; }
});

function restartLogin() {
  setChallenge(null);
  status.textContent = '';
  devices.hidden = true;
  form.hidden = false;
  form.elements.username.focus();
}

byId('xiaomi-restart').onclick = restartLogin;
byId('xiaomi-change-account').onclick = restartLogin;
byId('xiaomi-device-reload').onclick = async () => {
  try { await loadDevices({showEmpty:true}); }
  catch (error) { status.textContent = error.message; }
};
init().catch(error => { status.textContent = error.message; });

const pending = new Set();
window.addEventListener('message', async event => {
  if (event.origin !== location.origin || event.source !== widget.contentWindow) return;
  const data = event.data;
  if (data?.type !== 'missproc.xiaomi.device-add-requested' || data.version !== 1) return;
  const pullUrl = data.payload?.pull_url;
  if (typeof pullUrl !== 'string' || pullUrl.length > 4096 || pending.has(pullUrl)) return;
  const reportedName = data.payload?.device?.name ?? data.payload?.device?.device_name;
  const name = typeof reportedName === 'string' && reportedName.trim() ? reportedName.trim() : '小米摄像头';
  pending.add(pullUrl);
  status.textContent = '正在接入“' + name + '”…';
  try {
    const response = await fetch('../api/setup/xiaomi/link', {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ name, pullUrl }),
    });
    const result = await response.json();
    if (!response.ok) throw new Error(result.message || '暂时无法接入摄像头，请重试。');
    if (/^xiaomi-[a-f0-9]{24}$/.test(result.cameraId || '')) {
      showLive(result.cameraId);
      status.textContent = '“' + name + '”已添加，可以查看直播。';
    } else {
      status.textContent = '已连接“' + name + '”。可以继续选择其他设备，也可以返回摄像头列表检查画面。';
    }
  } catch (error) {
    status.textContent = error.message || '暂时无法接入摄像头，请重试。';
  } finally {
    pending.delete(pullUrl);
  }
});
