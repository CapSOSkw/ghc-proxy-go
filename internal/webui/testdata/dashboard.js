(() => {
  const literal = '<img src=x onerror=alert(1)>';
  const state = {
    signed_in:false, device_flow:{status:'idle'}, models:0, account_type:'business',
    token_expires_at:'2030-01-01T00:00:00Z', last_error:literal,
    last_rejection:{at:'2026-01-01T00:00:00Z',path:'/responses',kind:'rate_limited',status:403,recovered:true}
  };
  const models = {data:[{id:literal, supported_endpoints:['/responses'], capabilities:{limits:{max_context_window_tokens:12345}}}]};
  const targets = ['codex-catalog','codex-config','claude-settings'];
  let exports = 0, refreshes = 0, reads = 0, copied, token, proxyPuts = [];
  const proxy = {enabled:false, url:'', environment_proxy:''};
  Object.defineProperty(navigator, 'clipboard', {value:{writeText: s => {copied=s;}}});
  window.fetch = async (path, options) => {
    const respond = data => ({ok:true,json:async () => data});
    if (options.method === 'GET') {
      if (path === '/api/providers/status') return respond(state);
      if (path === '/v1/models/full/') return respond(models);
      if (path === '/api/requests/recent?limit=30') {
        reads++;
        return respond(Array.from({length:30}, (_, i) => ({
          started_at:'2026-01-01', path:'/responses', model:'alias-'+(35-i), upstream_model:literal,
          request_bytes:34603008, retry_bytes:i ? 0 : 28311552, omitted_media:i ? 0 : 4,
          upstream_status:i ? 413 : 200, status:200, duration_ms:42, stream:true, input_tokens:15, output_tokens:16, cached_tokens:17
        })));
      }
      if (path === '/api/upstream-proxy') return respond({...proxy});
      if (path === '/api/client-configs/export') {
        exports++;
        return respond({
          codex_catalog:{content:'codex-catalog'+literal},
          codex_config:{content:'codex-config'+literal},
          claude_settings:{content:'claude-settings'+literal}
        });
      }
    }
    if (options.method === 'PUT' && path === '/api/upstream-proxy') {
      const input = JSON.parse(options.body);
      proxyPuts.push(input);
      if (input.enabled && !input.url) return {ok:false, statusText:'Bad Request', json:async () => ({error:'enter a proxy URL before turning the proxy on'})};
      Object.assign(proxy, input);
      return respond({...proxy});
    }
    if (options.method === 'POST') {
      if (path === '/api/update' && options.headers['X-GHC-Update'] === 'latest') {
        return respond({version:'v1.2.3', restarting:false});
      }
      if (path === '/v1/models/full/refresh') {
        refreshes++;
        return respond(models);
      }
      if (path === '/api/auth/copilot/github/device-login') {
        state.device_flow = {status:'pending', user_code:'FAKE-CODE', verification_uri:'https://github.com/login/device',
          expires_at:new Date(Date.now()+60000).toISOString()};
        return respond(state.device_flow);
      }
      if (path === '/api/auth/copilot/github/cancel') {
        state.device_flow = {status:'idle'};
        return respond(state.device_flow);
      }
      if (path === '/api/auth/copilot/github/import-gh' || path === '/api/auth/copilot/github/token') {
        if (options.body) token = JSON.parse(options.body).token;
        state.signed_in = true;
        state.models = 1;
        return respond(state);
      }
      if (path === '/api/auth/copilot/github/logout') {
        state.signed_in = false;
        state.models = 0;
        return respond(state);
      }
    }
    throw new Error('Unexpected route ' + path);
  };

  const get = id => document.getElementById(id);
  const has = (id, s) => get(id).textContent.includes(s);
  const wait = (ms=10) => new Promise(resolve => setTimeout(resolve, ms));
  const click = async id => { get(id).click(); await wait(); };
  function check(ok, message) { if (!ok) throw new Error(message); }

  window.addEventListener('load', async () => {
    try {
      await wait();
      check(has('state','Signed out') && has('errors',literal) && has('identity','2030'), 'status');
      check(has('rejection','rate_limited') && has('rejection','Recovered'), 'rejection');
      check(has('recent','42 ms') && has('recent',literal) && has('recent','16'), 'recent');
      check(has('recent','33.00 MiB → 27.00 MiB') && has('recent','4 older media omitted') && has('recent','Upstream 413'), 'media recovery');
      const rows = get('recent').rows;
      check(rows.length === 30 && rows[0].textContent.includes('alias-35') &&
        rows[29].textContent.includes('alias-6'), 'recent request count and order');
      await click('update');
      check(has('updateStatus','Up to date · v1.2.3') && !get('update').disabled, 'update');
      await click('device-login');
      check(!get('device').hidden && has('code','FAKE-CODE') && get('verify').href === 'https://github.com/login/device', 'device flow');
      const first = get('countdown').textContent;
      await wait(2100);
      check(first && first !== get('countdown').textContent, 'countdown');
      await click('cancel');
      check(get('device').hidden && !has('code','FAKE-CODE'), 'cancel');
      await click('import-gh');
      check(has('state','Signed in') && has('models',literal) && has('models','12345') && has('models','/responses'), 'import and models');
      await click('refresh');
      check(refreshes === 1 && exports === 0, 'manual refresh or unsolicited export');
      await click('preview');
      for (const target of targets) {
        get('target').value = target;
        get('target').dispatchEvent(new Event('change'));
        check(!get('contents').hidden && has('content',target+literal), 'preview ' + target);
        check(get('download').pathname === '/api/client-configs/download/' + target, 'download');
        await click('copy');
        check(copied === target+literal, 'copy');
      }
      check(exports === 1 && !document.querySelector('img'), 'extra export or HTML injection');
      await click('logout');
      check(has('state','Signed out') && !has('models',literal) && !get('content').textContent, 'logout');
      const input = get('token').querySelector('input');
      input.value = 'synthetic';
      get('token').requestSubmit();
      await wait(1300);
      check(token === 'synthetic' && !input.value && reads > 1, 'manual token or auto refresh');
      check(has('route','connect directly') && has('proxyState','Off') && !get('proxyOn').checked, 'proxy initial');
      get('proxyOn').click();
      await wait();
      check(!get('proxyOn').checked && has('proxyError','proxy URL') && proxyPuts.length === 1, 'proxy without URL');
      get('proxyUrl').value = ' http://127.0.0.1:10808 ';
      get('proxyOn').click();
      await wait();
      check(get('proxyOn').checked && has('proxyState','On') && has('route','through http://127.0.0.1:10808') && !get('proxyError').textContent, 'proxy on');
      check(proxyPuts[1].enabled === true && proxyPuts[1].url === 'http://127.0.0.1:10808', 'proxy request');
      get('proxyOn').click();
      await wait();
      check(!get('proxyOn').checked && has('route','connect directly') && get('proxyUrl').value === 'http://127.0.0.1:10808', 'proxy off keeps URL');
      Object.assign(proxy, {enabled:true, url:'socks5://127.0.0.1:1080'});
      await wait(3100);
      check(get('proxyOn').checked && get('proxyUrl').value === 'socks5://127.0.0.1:1080' && has('route','socks5://'), 'proxy change from another tab');
      get('proxyUrl').value = 'http://typing';
      Object.assign(proxy, {enabled:false});
      await wait(3100);
      check(!get('proxyOn').checked && get('proxyUrl').value === 'http://typing', 'poll keeps unsaved URL');
      document.title = 'PASS';
    } catch (error) { document.title = 'FAIL ' + error.message; }
  });
})();
