const widget = document.getElementById('provider-widget');
const status = document.getElementById('provider-status');
const live = document.getElementById('provider-live');
if (window.isSecureContext) {
  const target = new URL('./proc/xiaomi/', location.href);
  target.searchParams.set('parent_origin', location.origin);
  widget.src = target.href;
} else {
  widget.hidden = true;
  status.textContent = '请用迅雷 App 的手机入口打开此应用，或通过已配置 HTTPS 的 NAS 地址授权。';
}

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
      const livePage = new URL('../', location.href);
      livePage.searchParams.set('camera', result.cameraId);
      live.href = livePage.href;
      live.hidden = false;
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
