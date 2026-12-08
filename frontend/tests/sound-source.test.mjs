import assert from 'node:assert/strict';
import test from 'node:test';
import { SoundSourceEngine } from '../src/services/soundSourceEngine.ts';

const song = { id: 'tx_SongMID', source: 'tx', name: '测试', singer: '甲', album: '测试集', duration: 99,
  cover: '', songmid: 'SongMID', strMediaMid: 'MediaMID', albumMid: 'AlbumMID', types: ['128k', '320k', 'flac'] };
const selectedUrl = 'https://audio.example.invalid/test';
const fallback = { url: 'https://audio.example.invalid/fallback', format: 'mp3', quality: '128k', resolver: '内置' };
const script = (result) => `
lx.send('inited', { sources: { tx: { actions: ['musicUrl'], qualitys: ['128k', '320k'] } } });
lx.on('request', ({ source, info: { type, musicInfo } }) => {
  if (source !== 'tx' || type !== '320k' || musicInfo.songmid !== 'SongMID' || musicInfo.strMediaMid !== 'MediaMID' ||
      musicInfo.meta.strMediaMid !== 'MediaMID' || musicInfo.albumMid !== 'AlbumMID') throw new Error('参数不匹配');
  return ${JSON.stringify(result)};
});`;

async function verify(t, probeResponse, run, custom = true) {
  const engine = SoundSourceEngine.getInstance();
  assert.equal(engine.initFromScript(script(selectedUrl), custom), true);
  t.after(() => { engine.clearSource(); delete globalThis.lx; });
  const requests = [];
  t.mock.method(globalThis, 'fetch', async (url, options) => {
    requests.push(url);
    if (url === '/api/probe-audio') {
      assert.equal(options.method, 'POST');
      assert.deepEqual(JSON.parse(options.body), { url: selectedUrl });
      return probeResponse;
    }
    if (url.startsWith('/api/resolve?')) return Response.json(fallback);
    throw new Error('不应从浏览器直接探测音频 CDN');
  });
  await run(engine, requests);
}

test('选中音源先于内置解析，保留文件 MID，以实际音频头定格式', async (t) => {
  await verify(t, Response.json({ format: 'mp3' }), async (engine, requests) => {
    assert.deepEqual(engine.meta.supportedSources, ['tx']);
    const resolved = await engine.resolveAudioUrl(song, '320k');
    assert.equal(resolved.url, selectedUrl);
    assert.equal(resolved.actualQuality, '320k');
    assert.equal(resolved.format, 'mp3');
    assert.deepEqual(requests, ['/api/probe-audio']);
  });
});

test('脚本地址非音频才使用内置匹配，音源测试模式不伪报成功', async (t) => {
  await verify(t, new Response('', { status: 502 }), async (engine, requests) => {
    const resolved = await engine.resolveAudioUrl(song, '320k');
    assert.equal(resolved.url, fallback.url);
    assert.equal(requests[0], '/api/probe-audio');
    assert.match(requests[1], /^\/api\/resolve\?/);
    requests.length = 0;
    await assert.rejects(engine.resolveAudioUrl(song, '320k', { selectedOnly: true }), /当前音源/);
    assert.deepEqual(requests, ['/api/probe-audio']);
  });
});

test('内置模式仍以后端为主，关闭降级时不返回其他音质', async (t) => {
  await verify(t, Response.json({ format: 'mp3' }), async (engine, requests) => {
    assert.equal((await engine.resolveAudioUrl(song, '320k')).url, fallback.url);
    assert.equal(requests.length, 1);
    await assert.rejects(engine.resolveAudioUrl(song, 'flac', { allowQualityFallback: false }), /未找到/);
    assert.equal(requests.length, 2);
  }, false);
});
