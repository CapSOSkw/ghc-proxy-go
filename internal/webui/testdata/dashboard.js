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
  const media = {enabled:true, target_mib:28, preview_edge:1280, jpeg_quality:82};
  const mediaPuts = [];
  const diagnostics = [
    {request_bytes:34603008, retry_bytes:28311552, omitted_media:4, initial_upstream_status:413, size_rejected:true, size_recovered:true},
    {upstream_status:413, size_rejected:true, error:'request_too_large'},
    {request_bytes:34603008, retry_bytes:20971520, preflight:true, compressed_media:2, deduplicated_media:3,
      image_bytes:25165824, audio_bytes:4096, user_media_bytes:8388608},
    {size_rejected:true, error:'request_too_large'},
    {cached_rejection:true, status:413, upstream_status:0, error:'request_too_large'},
    {size_rejected:true, error:literal},
    {size_rejected:true, size_recovered:true, compressed_media:1, request_bytes:3072, retry_bytes:2048}
  ];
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
          request_bytes:1024, upstream_status:200, status:200, duration_ms:42, stream:true,
          input_tokens:15, output_tokens:16, cached_tokens:17, ...diagnostics[i]
        })));
      }
      if (path === '/api/upstream-proxy') return respond({...proxy});
      if (path === '/api/media-optimization') return respond({...media});
      if (path === '/api/client-configs/export') {
        exports++;
        return respond({
          codex_catalog:{content:'codex-catalog'+literal},
          codex_config:{content:'codex-config'+literal},
          claude_settings:{content:'claude-settings'+literal}
        });
      }
    }
    if (options.method === 'PUT' && path === '/api/media-optimization') {
      const input = JSON.parse(options.body);
      mediaPuts.push(input);
      if (mediaPuts.length === 1) return {ok:false,json:async () => ({error:'Could not save config.json.'})};
      Object.assign(media, input);
      return respond({...media});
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
      const rows = get('recent').rows;
      const diag = i => rows[i].cells[9].textContent;
      check(rows[0].cells[3].textContent === '200' && rows[0].cells[8].textContent === '413 → 200' &&
        diag(0).includes('33.00 MiB → 27.00 MiB') && diag(0).includes('Retry · 4 older media omitted'), 'media recovery');
      check(rows[1].cells[8].textContent === '413' && diag(1).includes('Request too large'), 'upstream 413');
      check(diag(2).includes('Preflight · 3 duplicates removed · 2 compressed') &&
        diag(2).includes('Images 24.00 MiB · Audio 4 KiB · User media 8.00 MiB'), 'preflight');
      check(rows[3].cells[8].textContent === '200' && diag(3).includes('Request too large'), 'streamed size error');
      check(rows[4].cells[8].textContent === 'Not sent' && diag(4).includes('Upload skipped'), 'cached rejection');
      check(diag(5).includes(literal) && !diag(5).includes('Recovered') && diag(6).includes('Recovered after size rejection'), 'streamed recovery');
      check(diag(7) === '1 KiB', 'ordinary request');
      check(document.documentElement.scrollWidth <= innerWidth && get('requests').scrollWidth <= get('requests').parentElement.clientWidth + 1,
        'dashboard overflow at ' + innerWidth);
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
      check(!get('mediaFields').disabled && get('mediaOn').checked && get('targetMiB').value === '28' &&
        get('previewEdge').value === '1280' && get('jpegQuality').value === '82', 'media settings');
      Object.assign(media, {target_mib:24});
      Object.assign(proxy, {enabled:true, url:'socks5://127.0.0.1:1080'});
      await wait(3100);
      check(get('proxyOn').checked && get('proxyUrl').value === 'socks5://127.0.0.1:1080' && has('route','socks5://'), 'proxy change from another tab');
      check(get('targetMiB').value === '24', 'media change from another tab');
      const enter = (id, value) => {
        get(id).value = value;
        get(id).dispatchEvent(new Event('input', {bubbles:true}));
      };
      enter('previewEdge', 319);
      check(!get('mediaForm').checkValidity(), 'invalid preview edge');
      enter('previewEdge', 0);
      enter('targetMiB', 20);
      enter('jpegQuality', 70);
      get('mediaOn').click();
      check(get('mediaForm').checkValidity() && has('mediaStatus','Unsaved'), 'media edit');
      await click('saveMedia');
      check(has('mediaError','Could not save') && !get('mediaFields').disabled, 'media save failed');
      get('proxyUrl').value = 'http://typing';
      Object.assign(proxy, {enabled:false});
      await wait(3100);
      check(!get('proxyOn').checked && get('proxyUrl').value === 'http://typing', 'poll keeps unsaved URL');
      check(!get('mediaOn').checked && get('targetMiB').value === '20' && get('previewEdge').value === '0' &&
        has('mediaError','Could not save'), 'poll keeps unsaved media values');
      await click('saveMedia');
      check(mediaPuts.length === 2 && !media.enabled && media.target_mib === 20 && media.preview_edge === 0 &&
        media.jpeg_quality === 70 && has('mediaStatus','Saved') && !get('mediaError').textContent, 'media save');
      document.title = 'PASS';
    } catch (error) { document.title = 'FAIL ' + error.message; }
  });
})();
