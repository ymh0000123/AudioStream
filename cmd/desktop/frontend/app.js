(() => {
  const $ = (id) => document.getElementById(id);
  const form = $('settings');
  const fields = $('fields');
  const backend = $('backend');
  const device = $('device');
  const port = $('port');
  const toggle = $('toggle');
  const copy = $('copy');
  const open = $('open');
  const qr = $('qr');
  const labels = {idle: '等待启动', starting: '正在启动', running: '正在串流', stopping: '正在停止', error: '串流未就绪'};
  let snapshot = {state: 'idle'};
  let pending = false;
  let generation = 0;
  let actionError = '';
  let statusError = '';
  let copyTimer;

  function api() {
    const app = window.go?.main?.App;
    if (!app) throw new Error('桌面服务尚未就绪，请重新打开窗口。');
    return app;
  }

  function render() {
    const {state, error, clients, format, localURL, lanURL, qrCode} = snapshot;
    const active = state === 'running';
    const canStop = active || state === 'starting';
    const message = actionError || statusError || error || '';
    $('status-title').dataset.state = state;
    if ($('state-label').textContent !== labels[state]) $('state-label').textContent = labels[state];
    $('clients').textContent = active ? String(clients) : '—';
    $('format').textContent = format || '—';
    $('address').textContent = lanURL || (active ? '未找到局域网地址' : '未生成播放地址');
    $('connection-hint').textContent = active
      ? (lanURL ? '在同一局域网的手机上扫码，即可打开播放器。' : '请检查网络连接，或打开本机播放器。')
      : '启动后，手机与电脑连接同一网络即可扫码收听。';
    if ($('error').textContent !== message) $('error').textContent = message;
    $('error').hidden = !message;
    if (qrCode && qr.getAttribute('src') !== qrCode) qr.src = qrCode;
    if (!qrCode) qr.removeAttribute('src');
    qr.hidden = !qrCode;
    $('qr-placeholder').hidden = !!qrCode;
    fields.disabled = pending || canStop || state === 'stopping';
    toggle.disabled = pending || state === 'stopping';
    toggle.dataset.mode = canStop ? 'stop' : 'start';
    toggle.textContent = canStop ? '停止串流' : state === 'stopping' ? '正在停止…' : '启动串流';
    copy.disabled = pending || !lanURL;
    open.disabled = pending || !localURL;
  }

  async function perform(action) {
    if (pending) return;
    pending = true;
    generation++;
    actionError = '';
    render();
    try {
      const app = api();
      await action(app);
      snapshot = await app.Status();
      statusError = '';
    } catch (error) {
      actionError = error?.message || String(error);
    } finally {
      pending = false;
      render();
    }
  }

  async function poll() {
    if (!pending) {
      const ticket = generation;
      try {
        const next = await api().Status();
        if (ticket === generation) {
          snapshot = next;
          statusError = '';
          render();
        }
      } catch (error) {
        if (ticket === generation) {
          statusError = error?.message || String(error);
          render();
        }
      }
    }
    setTimeout(poll, 750);
  }

  backend.addEventListener('change', () => {
    const useFFmpeg = backend.value === 'ffmpeg';
    $('device-field').hidden = !useFFmpeg;
    device.required = useFFmpeg;
  });
  form.addEventListener('submit', (event) => {
    event.preventDefault();
    if (snapshot.state === 'stopping') return;
    perform((app) => toggle.dataset.mode === 'stop'
      ? app.Stop() : app.Start(backend.value, device.value.trim(), port.valueAsNumber));
  });
  open.addEventListener('click', () => perform((app) => app.OpenPlayer()));
  copy.addEventListener('click', () => perform(async (app) => {
    await app.CopyAddress();
    copy.textContent = '已复制';
    $('action-feedback').textContent = '已复制播放地址';
    clearTimeout(copyTimer);
    copyTimer = setTimeout(() => {
      copy.textContent = '复制地址';
      $('action-feedback').textContent = '';
    }, 1800);
  }));

  render();
  poll();
})();
