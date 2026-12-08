import CryptoJS from 'crypto-js';
import type { MusicQuality, MusicSource, SongEntity, SoundSourceMeta } from '../types/music';

const qualities: MusicQuality[] = ['128k', '320k', 'flac'];
const platforms: MusicSource[] = ['kg', 'tx', 'wy', 'kw', 'mg'];
const scriptBudgetMs = 22_000;

type ResolveOptions = { allowQualityFallback?: boolean; preview?: boolean; selectedOnly?: boolean };

function networkUrl(value: unknown): string | null {
  if (typeof value !== 'string' || value.length > 8192) return null;
  const text = value.trim();
  try {
    const url = new URL(text);
    return ['http:', 'https:'].includes(url.protocol) && !url.username && !url.password ? text : null;
  } catch { return null; }
}

type RequestHandler = (params: {
  source: MusicSource;
  action: 'musicUrl';
  info: {
    type: MusicQuality;
    musicInfo: {
      songmid: string;
      strMediaMid?: string;
      albumMid?: string;
      hash?: string;
      name?: string;
      singer?: string;
      source: MusicSource;
      meta: { songId: string; strMediaMid?: string; albumMid?: string; hash?: string; albumName: string };
    };
  };
}) => string | { url: string } | Promise<string | { url: string }>;

export interface ResolvedAudio {
  url: string;
  actualQuality: MusicQuality;
  format: 'mp3' | 'flac' | 'm4a';
  resolver: string;
}

/** 把各种输入统一转成字节数组（模拟 Node Buffer.from 的常用编码） */
function toBytes(data: any, encoding?: string): Uint8Array {
  if (typeof data === 'string') {
    const enc = (encoding || 'utf8').toLowerCase();
    if (enc === 'base64') {
      const binary = atob(data);
      return Uint8Array.from(binary, (c) => c.charCodeAt(0));
    }
    if (enc === 'hex') {
      const bytes: number[] = [];
      for (let i = 0; i + 1 < data.length; i += 2) bytes.push(parseInt(data.slice(i, i + 2), 16));
      return Uint8Array.from(bytes);
    }
    return new TextEncoder().encode(data);
  }
  if (data instanceof Uint8Array) return data;
  if (data instanceof ArrayBuffer) return new Uint8Array(data);
  if (Array.isArray(data)) return Uint8Array.from(data);
  if (data && typeof data === 'object' && data.buffer instanceof ArrayBuffer) {
    return new Uint8Array(data.buffer, data.byteOffset || 0, data.byteLength ?? data.length ?? 0);
  }
  return new TextEncoder().encode(String(data));
}

/** 字节数组按指定编码转字符串（对应 Buffer#toString） */
function bytesToString(bytes: Uint8Array, format?: string): string {
  const fmt = (format || 'utf8').toLowerCase();
  if (fmt === 'hex') return Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
  if (fmt === 'base64') {
    let binary = '';
    for (const b of bytes) binary += String.fromCharCode(b);
    return btoa(binary);
  }
  return new TextDecoder().decode(bytes);
}

/** Uint8Array ↔ crypto-js WordArray */
function bytesToWordArray(bytes: Uint8Array): any {
  const words: number[] = [];
  for (let i = 0; i < bytes.length; i++) words[i >>> 2] |= bytes[i] << (24 - (i % 4) * 8);
  return CryptoJS.lib.WordArray.create(words as any, bytes.length);
}

function wordArrayToBytes(wordArray: any): Uint8Array {
  const words: number[] = wordArray.words;
  const { sigBytes } = wordArray;
  const bytes = new Uint8Array(sigBytes);
  for (let i = 0; i < sigBytes; i++) {
    bytes[i] = (words[i >>> 2] >>> (24 - (i % 4) * 8)) & 0xff;
  }
  return bytes;
}

/** 洛雪 lx.utils 的浏览器兼容实现（crypto-js 提供同步的 MD5/AES） */
const lxUtils = {
  buffer: {
    from: (data: any, encoding?: string) => toBytes(data, encoding),
    bufToString: (buffer: any, format?: string) => bytesToString(toBytes(buffer), format),
  },
  crypto: {
    md5: (value: any) => CryptoJS.MD5(bytesToWordArray(toBytes(value))).toString(CryptoJS.enc.Hex),
    randomBytes: (size: number) => {
      const bytes = new Uint8Array(size);
      globalThis.crypto.getRandomValues(bytes);
      return bytes;
    },
    aesEncrypt: (buffer: any, mode = 'aes-128-cbc', key: any, iv?: any) => {
      const isEcb = /ecb/i.test(mode);
      const config: any = {
        mode: isEcb ? CryptoJS.mode.ECB : CryptoJS.mode.CBC,
        // 与洛雪保持一致：不做自动填充，由音源自行补齐块大小
        padding: CryptoJS.pad.NoPadding,
      };
      if (!isEcb) config.iv = bytesToWordArray(toBytes(iv ?? ''));
      const encrypted = CryptoJS.AES.encrypt(
        bytesToWordArray(toBytes(buffer)),
        bytesToWordArray(toBytes(key)),
        config,
      );
      return wordArrayToBytes(encrypted.ciphertext);
    },
    rsaEncrypt: () => {
      throw new Error('当前运行环境不支持 utils.crypto.rsaEncrypt');
    },
  },
};

export class SoundSourceEngine {
  private static instance: SoundSourceEngine;
  private requestHandler: RequestHandler | null = null;
  public meta: SoundSourceMeta = {
    name: '长青SVIP音源',
    version: '1.3.0',
    author: 'SVIP',
    description: '支持酷狗/QQ/网易/酷我/咪咕各平台直链解析',
    supportedSources: [],
    supportedQualities: [],
    status: 'loading'
  };
  private selected = false;
  private generation = 0;
  private declared: Map<MusicSource, MusicQuality[]> | null = null;

  private constructor() {}

  public static getInstance(): SoundSourceEngine {
    if (!SoundSourceEngine.instance) {
      SoundSourceEngine.instance = new SoundSourceEngine();
    }
    return SoundSourceEngine.instance;
  }

  public initFromScript(code: string, selected = false): boolean {
    const generation = ++this.generation;
    this.selected = selected;
    this.declared = null;
    // 每次激活重置注册和能力，不把上一个脚本的咪咕等平台带到新脚本。
    this.requestHandler = null;
    this.meta.supportedSources = [];
    this.meta.supportedQualities = [];
    this.meta.status = 'loading';
    this.meta.error = undefined;
    try {
      const nameMatch = code.match(/@name\s+([^\r\n]+)/);
      const versionMatch = code.match(/@version\s+([^\r\n]+)/);
      const authorMatch = code.match(/@author\s+([^\r\n]+)/);
      const descMatch = code.match(/@description\s+([^\r\n]+)/);
      const homepageMatch = code.match(/@homepage\s+([^\r\n]+)/);

      this.meta.name = nameMatch ? nameMatch[1].trim() : '自定义音源';
      this.meta.version = versionMatch ? versionMatch[1].trim() : '1.0.0';
      this.meta.author = authorMatch ? authorMatch[1].trim() : '未知';
      this.meta.description = descMatch ? descMatch[1].trim() : '';

      // 构造洛雪环境沙箱
      const sandboxLx = {
        EVENT_NAMES: {
          inited: 'inited',
          request: 'request',
          updateAlert: 'updateAlert'
        },
        // 洛雪运行时版本与环境标识：部分音源据此判断是否启用 utils、以及拼接 User-Agent
        version: '2.0.0',
        env: 'desktop',
        // 脚本元信息：flower/grass 等音源初始化时会直接读取 currentScriptInfo.version
        currentScriptInfo: {
          name: this.meta.name,
          description: this.meta.description,
          version: this.meta.version,
          author: this.meta.author,
          homepage: homepageMatch ? homepageMatch[1].trim() : undefined,
          rawScript: code
        },
        utils: lxUtils,
        request: (url: string, options: any, callback: (err: any, resp: any, body: any) => void) => {
          const headers = new Headers(options?.headers);
          const controller = new AbortController();
          const requestedTimeout = Number(options?.timeout);
          const timeout = requestedTimeout > 0 ? Math.min(30_000, requestedTimeout) : 15_000;
          const init: RequestInit = {
            method: (options?.method || 'GET').toUpperCase(),
            headers,
            signal: controller.signal
          };

          if (init.method === 'GET' || init.method === 'HEAD') {
            // 无请求体的方法忽略脚本附带的表单。
          } else if (options?.form) {
            init.body = new URLSearchParams(options.form).toString();
            if (!headers.has('content-type')) {
              headers.set('content-type', 'application/x-www-form-urlencoded');
            }
          } else if (options?.formData) {
            const fd = new FormData();
            for (const [k, v] of Object.entries(options.formData)) fd.append(k, v instanceof Blob ? v : String(v));
            headers.delete('content-type'); // 由浏览器添加真实的 boundary。
            init.body = fd;
          } else if (options?.body != null) {
            init.body =
              typeof options.body === 'string' ? options.body : JSON.stringify(options.body);
            if (typeof options.body === 'object' && !headers.has('content-type')) {
              headers.set('content-type', 'application/json');
            }
          }

          let cancelled = false;
          const timer = setTimeout(() => controller.abort(), timeout);
          async function readResponse() {
            const res = await fetch(url, init);
            const reader = res.body?.getReader();
            const limit = 2 * 1024 * 1024;
            const chunks: Uint8Array[] = [];
            let size = 0;
            try {
              if (Number(res.headers.get('content-length')) > limit) throw new Error('音源响应过大');
              while (reader) {
                const { done, value } = await reader.read();
                if (done) break;
                size += value.length;
                if (size > limit) throw new Error('音源响应过大');
                chunks.push(value);
              }
            } finally {
              await reader?.cancel().catch(() => undefined);
            }
            const buf = new Uint8Array(size);
            let offset = 0;
            for (const chunk of chunks) { buf.set(chunk, offset); offset += chunk.length; }
            let body: any = options?.binary ? buf : new TextDecoder().decode(buf);
            if (!options?.binary) {
              try {
                body = JSON.parse(body);
              } catch {
                /* 非 JSON 响应保持字符串 */
              }
            }
            return { statusCode: res.status, statusMessage: res.statusText, headers: Object.fromEntries(res.headers), body };
          }
          void readResponse().finally(() => clearTimeout(timer)).then(
            response => { if (!cancelled) return callback(null, response, response.body); },
            () => { if (!cancelled) return callback(new Error(controller.signal.aborted ? '音源请求超时' : '音源网络或响应读取失败'), null, null); }
          ).catch(() => undefined);
          const cancel = () => { cancelled = true; clearTimeout(timer); controller.abort(); };
          return Object.assign(cancel, { abort: cancel });
        },
        on: (event: string, handler: any) => {
          if (generation === this.generation && event === 'request' && typeof handler === 'function') {
            this.requestHandler = handler;
          }
        },
        send: (event: string, data: any) => {
          if (generation === this.generation && event === 'inited') {
            if (data?.status === false) throw new Error('音源初始化未通过');
            this.meta.status = 'active';
            if (data?.sources && typeof data.sources === 'object') {
              this.declared = new Map(platforms.flatMap((source) => {
                const capability = data.sources[source];
                if (!capability || Array.isArray(capability.actions) && !capability.actions.includes('musicUrl')) return [];
                const types = Array.isArray(capability.qualitys) ? qualities.filter(q => capability.qualitys.includes(q)) : [];
                return [[source, types] as const];
              }));
              this.meta.supportedSources = [...this.declared.keys()];
              this.meta.supportedQualities = qualities.filter(q => [...this.declared!.values()].some(types => types.includes(q)));
            }
          }
        }
      };

      // 在当前窗口上下文中执行
      const runner = new Function('globalThis', `
        globalThis.lx = arguments[1];
        ${code}
      `);

      runner(globalThis, sandboxLx);

      if (!this.requestHandler) {
        this.meta.status = 'error';
        this.meta.error = '脚本未注册 lx.on("request") 处理器，无法解析音源';
        return false;
      }

      this.meta.status = 'active';
      return true;
    } catch {
      this.requestHandler = null;
      this.meta.status = 'error';
      this.meta.error = '音源脚本初始化失败，请检查脚本与洛雪协议是否兼容';
      return false;
    }
  }

  /** 当前音源是否已成功注册解析处理器 */
  public isReady(): boolean {
    return this.requestHandler !== null;
  }

  public clearSource(): void {
    this.initFromScript('');
  }

  /**
   * 用户显式导入的脚本先取链；内置音源保持后端优先。任何成功候选都要通过字节探测。
   */
  public async resolveAudioUrl(
    song: SongEntity,
    targetQuality: MusicQuality,
    options: ResolveOptions = {},
  ): Promise<ResolvedAudio> {
    const selectedFirst = this.selected || options.selectedOnly;
    if (selectedFirst) {
      const result = await this.resolveFromScript(song, targetQuality, options);
      if (result) return result;
    }
    if (!options.selectedOnly) {
      const result = await this.resolveFromBackend(song, targetQuality);
      if (result && (options.allowQualityFallback !== false || result.actualQuality === targetQuality)) return result;
    }
    if (!selectedFirst) {
      const result = await this.resolveFromScript(song, targetQuality, options);
      if (result) return result;
    }
    throw new Error(options.selectedOnly ? '当前音源未返回可用音频，请检查平台与网络' : '未找到通过验证的音频直链');
  }

  private async resolveFromScript(song: SongEntity, targetQuality: MusicQuality, options: ResolveOptions): Promise<ResolvedAudio | null> {
    const handler = this.requestHandler;
    const generation = this.generation;
    const name = this.meta.name;
    const declared = this.declared?.get(song.source);
    if (!handler || this.declared && !declared) return null;
    const index = qualities.indexOf(targetQuality);
    const order = options.allowQualityFallback === false ? [targetQuality] : [targetQuality,
      ...qualities.slice(0, index).reverse(), ...(options.preview ? qualities.slice(index + 1) : [])];
    const allowed = order.filter(q => (!declared?.length || declared.includes(q)) && (!song.types?.length || song.types.includes(q)));
    const deadline = Date.now() + scriptBudgetMs;
    for (const quality of allowed) {
      const remaining = deadline - Date.now();
      if (remaining < 1 || this.generation !== generation) break;
      let timer: ReturnType<typeof setTimeout> | undefined;
      try {
        const pending = handler({
          source: song.source,
          action: 'musicUrl',
          info: {
            type: quality,
            musicInfo: {
              songmid: song.songmid,
              strMediaMid: song.strMediaMid,
              albumMid: song.albumMid,
              hash: song.hash ?? (song.source === 'kg' ? song.songmid : undefined),
              name: song.name,
              singer: song.singer,
              source: song.source,
              meta: { songId: song.songmid, albumName: song.album, strMediaMid: song.strMediaMid,
                albumMid: song.albumMid, hash: song.hash ?? (song.source === 'kg' ? song.songmid : undefined) }
            }
          }
        });

        const result = await Promise.race([pending, new Promise<never>((_, reject) => {
          timer = setTimeout(() => reject(new Error('音源解析超时')), remaining);
        })]);
        const url = networkUrl(typeof result === 'object' ? result?.url : result);
        const probeBudget = deadline - Date.now();
        if (!url || probeBudget < 1 || this.generation !== generation) continue;
        const probe = await fetch('/api/probe-audio', {
          method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify({ url }),
          signal: AbortSignal.timeout(Math.min(5500, probeBudget)),
        });
        if (!probe.ok) continue;
        const { format } = await probe.json();
        if (this.generation !== generation || (format !== 'mp3' && format !== 'flac' && !(format === 'm4a' && options.preview))) continue;
        if (quality === 'flac' && format !== 'flac') continue;
        const actualQuality = format === 'flac' ? 'flac' : quality;
        if (options.allowQualityFallback === false && actualQuality !== targetQuality) continue;
        return { url, actualQuality, format, resolver: `${name} (直链)` };
      } catch {
        // 不记录脚本异常正文、签名地址或请求头，继续验证下一档候选。
      } finally { clearTimeout(timer); }
    }
    return null;
  }

  /** 后端统一解析（/api/resolve） */
  private async resolveFromBackend(
    song: SongEntity,
    quality: MusicQuality
  ): Promise<ResolvedAudio | null> {
    try {
      const params = new URLSearchParams({
        source: song.source || '',
        songmid: song.songmid || '',
        title: song.name || '',
        singer: song.singer || '',
        quality
      });
      const resp = await fetch(`/api/resolve?${params.toString()}`, { signal: AbortSignal.timeout(25_000) });
      if (!resp.ok) return null;
      const data = await resp.json();
      const url = networkUrl(data?.url);
      if (!url || !qualities.includes(data.quality) || !['mp3', 'flac'].includes(data.format)) return null;
      return {
        url,
        actualQuality: data.quality,
        format: data.format,
        resolver: data.resolver || '后端统一解析'
      };
    } catch {
      return null;
    }
  }
}
