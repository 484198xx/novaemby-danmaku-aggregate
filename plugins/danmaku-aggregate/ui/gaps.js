(() => {
  const root = document.getElementById("interface-gaps");
  if (!root) return;

  const knownPlayers = ["Hills", "SenPlayer", "Yamby", "Switchfin", "Infuse", "VidHub", "WWPlayer", "Rex"];
  const knownPlatforms = [["Android TV", /android[\s_-]*tv/i], ["Android", /\bandroid\b/i],
    ["Windows", /\bwindows\b/i], ["Apple TV", /\b(?:tvos|apple tv)\b/i], ["iOS", /\b(?:ios|iphone|ipad)\b/i],
    ["macOS", /\b(?:macos|mac os)\b/i]];
  const endpoint = "/api/v1/admin/emby/unhandled";
  const maxRows = 12;
  const dateFormat = new Intl.DateTimeFormat("zh-CN", {
    year: "numeric", month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23",
  });
  const clock = new Intl.DateTimeFormat("zh-CN", {hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23"});
  const secretSegments = new Set(["danmu-source", "apikey", "api-key", "api_key", "accesskey", "access_key", "token", "tokens",
    "key", "password", "secret", "authorization", "auth", "authentication"]);

  root.classList.add("interface-gaps");
  root.innerHTML = `
    <div class="gaps-header">
      <h2 id="interface-gaps-title"><svg class="icon" aria-hidden="true"><use href="#i-player"/></svg>播放器诊断</h2>
      <button class="gaps-refresh" type="button" aria-label="刷新诊断"><svg class="icon" aria-hidden="true"><use href="#i-refresh"/></svg>刷新</button>
    </div>
    <div class="gaps-playback-block">
      <p class="gaps-playback-empty">正在读取播放记录…</p>
      <ul class="gaps-playback" aria-label="各播放器最近活动"></ul>
    </div>
    <details class="gaps-audit">
      <summary class="gaps-audit-header">
        <span>接口缺口</span>
        <span class="gaps-audit-summary">读取中</span>
      </summary>
      <div class="gaps-audit-body">
        <div class="gaps-actions">
          <label class="visually-hidden" for="gaps-scope">接口统计范围</label>
          <select class="gaps-scope" id="gaps-scope" disabled>
            <option value="danmaku">弹幕相关</option>
            <option value="all">全部接口</option>
          </select>
          <button class="gaps-copy" type="button" disabled>复制诊断</button>
        </div>
        <p class="gaps-status" role="status">正在读取宿主接口统计…</p>
        <div class="gaps-columns" aria-hidden="true" hidden>
          <span>方法与路径</span><span>客户端</span><span>接口最后触发</span><span>总次数</span>
        </div>
        <ul class="gaps-list" aria-label="宿主未实现接口记录"></ul>
        <p class="gaps-copy-feedback" role="status" hidden></p>
      </div>
    </details>`;

  const find = (selector) => root.querySelector(selector);
  const refresh = find(".gaps-refresh");
  const copy = find(".gaps-copy");
  const scope = find(".gaps-scope");
  const auditSummary = find(".gaps-audit-summary");
  const status = find(".gaps-status");
  const list = find(".gaps-list");
  let recent = [];
  let audit = [];
  let visible = [];
  let loaded = false;
  let loadError = "";
  let pending = false;
  let stale = false;

  function playerName(raw) {
    if (typeof raw !== "string") return "";
    return knownPlayers.find((name) => new RegExp(`(?:^|[^a-z])${name}(?:$|[^a-z])`, "i").test(raw)) || "";
  }

  function timestamp(raw) {
    if (typeof raw !== "number" && typeof raw !== "string") return 0;
    if (typeof raw === "number" || /^\d+$/.test(raw)) {
      const value = Number(raw);
      return value > 0 && Number.isFinite(value) && value < 8.64e15 ? (value < 1e11 ? value * 1000 : value) : 0;
    }
    return Date.parse(raw) || 0;
  }

  function integer(raw) {
    const value = Number(raw);
    return Number.isSafeInteger(value) && value > 0 ? value : 0;
  }

  function safePath(raw) {
    if (typeof raw !== "string") return null;
    const path = raw.split(/[?#]/, 1)[0];
    if (!/^\/(?!\/)/.test(path) || path.length > 600 || /[\\\s]/.test(path)) return null;
    const parts = path.split("/").slice(1);
    const decoded = parts.map((part) => {
      try { return decodeURIComponent(part).toLowerCase(); }
      catch { return ""; }
    });
    const native = path.match(/^\/(?:(?:emby|mediabrowser)\/)?api\/danmu\/([A-Za-z0-9_-]{1,128})(?:\/raw)?\/?$/i);
    const idPosition = native ? (["emby", "mediabrowser"].includes(decoded[0]) ? 3 : 2) : -1;
    const safe = parts.map((part, index) => {
      if (!part && index === parts.length - 1) return "";
      if (secretSegments.has(decoded[index - 1])) return "…";
      if (index === idPosition && /^\d{1,20}$/.test(part)) return part;
      if (index === idPosition) return "…";
      if (/^(?::[a-z][a-z0-9]{0,28}|\{[a-z][a-z0-9]{0,28}\})$/i.test(part)) return part;
      const looksOpaque = /^[a-f\d]{16,}$/i.test(part)
        || (part.length >= 16 && /\d/.test(part))
        || (part.length > 24 && !/^[A-Z][a-z]+(?:[A-Z][a-z]+)+$/.test(part));
      if (!looksOpaque && /^[A-Za-z][A-Za-z0-9_.-]{0,47}$/.test(part)) return part;
      return "…";
    });
    return {
      path: `/${safe.join("/")}`,
      itemId: native?.[1] || "",
      related: decoded.some((part) => /^(?:danmu|danmaku|dandanplay)(?:[-_].*)?$/.test(part)),
    };
  }

  function auditEntry(raw) {
    const path = safePath(raw?.path);
    const method = typeof raw?.method === "string" ? raw.method.toUpperCase() : "";
    if (!path || !/^(GET|HEAD|POST|PUT|PATCH|DELETE|OPTIONS)$/.test(method)) return null;
    const clientCounts = new Map();
    const players = new Set();
    for (const entry of Array.isArray(raw.clients) ? raw.clients : []) {
      const value = typeof entry?.name === "string" ? entry.name : "";
      const player = playerName(value);
      if (player) players.add(player);
      const platform = player ? knownPlatforms.find(([, pattern]) => pattern.test(value))?.[0] : "";
      const name = [player || "其他客户端", platform].filter(Boolean).join(" ");
      clientCounts.set(name, (clientCounts.get(name) || 0) + integer(entry?.count));
    }
    const clients = [...clientCounts].map(([name, count]) => count ? `${name} ${count} 次` : name).join("、");
    return {
      ...path, method, players, clients: clients || "未记录",
      related: path.related || (typeof raw.hint === "string" && /弹幕|danmu|dandanplay/i.test(raw.hint)),
      lastAt: timestamp(raw.lastAt), count: integer(raw.count),
    };
  }

  function nearPlayback(then, now) {
    return then >= now - 12000 && then <= now + 120000;
  }

  function summarizeRecent(entries) {
    const playback = new Map();
    const requests = [];
    const statuses = new Map();
    for (const row of entries) {
      const client = playerName(row?.fields?.client);
      const at = timestamp(row?.at);
      if (!at) continue;
      const userId = String(row.fields?.userId ?? "");
      if (row.event === "playback.started" && client && at >= (playback.get(client)?.at || 0)) {
        playback.set(client, {at, userId, itemId: String(row.fields?.itemId ?? "")});
      }
      if (row.event === "request.start") {
        requests.push({client, at, userId, itemId: String(row.fields?.itemId ?? ""), id: row.requestId});
      }
      if (row.event === "request.end") statuses.set(row.requestId, integer(row.fields?.status));
    }
    const watched = new Set([...playback.keys(), ...requests.map(({client}) => client).filter(Boolean)]);
    return [...watched].map((client) => {
      const play = playback.get(client);
      const matching = requests.filter((request) => {
        if (!play) return request.client === client;
        if (!nearPlayback(request.at, play.at) || (request.client && request.client !== client)) return false;
        if (play.userId && request.userId && play.userId !== request.userId) return false;
        if (request.itemId) return request.itemId === play.itemId;
        return request.client === client;
      });
      const request = matching.sort((a, b) => {
        if (!play) return b.at - a.at;
        return Number(Boolean(b.itemId)) - Number(Boolean(a.itemId)) || Math.abs(a.at - play.at) - Math.abs(b.at - play.at);
      })[0];
      return {client, play, request, status: statuses.get(request?.id), at: play?.at || request?.at};
    }).sort((a, b) => b.at - a.at);
  }

  function hasRelatedAudit({client, play}) {
    return loaded && !loadError && audit.some((row) => row.related && row.players.has(client) &&
      (!row.itemId || row.itemId === play?.itemId));
  }

  function recentText(recentRow) {
    const {request, status: requestStatus} = recentRow;
    if (request) {
      const http = requestStatus ? ` · HTTP ${requestStatus}` : "";
      const note = recentRow.play && !request.itemId ? " · 同客户端" : "";
      return `已收到弹幕请求 ${clock.format(request.at)}${http}${note}`;
    }
    return hasRelatedAudit(recentRow) ? "暂未捕获弹幕请求，宿主曾记录该客户端的弹幕接口" : "暂未捕获弹幕请求";
  }

  function renderPlayback() {
    const container = find(".gaps-playback");
    const empty = find(".gaps-playback-empty");
    empty.hidden = recent.length > 0 && !stale;
    const children = recent.map((row) => {
      const item = document.createElement("li");
      const client = document.createElement("strong");
      client.textContent = row.client;
      const state = document.createElement("div");
      state.className = "gaps-player-state";
      item.append(client, state);
      if (row.request) {
        if (row.status) {
          const http = document.createElement("span");
          http.className = "gaps-http-status";
          http.textContent = `HTTP ${row.status}`;
          http.dataset.state = row.status >= 400 ? "warning" : row.status >= 200 && row.status < 300 ? "success" : "";
          state.append(row.status >= 400 ? "响应异常" : "已响应");
          state.append(http);
        } else {
          state.textContent = "已收到请求";
        }
        const requestedAt = document.createElement("time");
        requestedAt.className = "gaps-request-time";
        requestedAt.dateTime = new Date(row.request.at).toISOString();
        requestedAt.textContent = `请求 ${clock.format(row.request.at)}`;
        item.append(requestedAt);
        if (row.play && !row.request.itemId) {
          const note = document.createElement("span");
          note.className = "gaps-request-note";
          note.textContent = "同一播放器的请求，未提供媒体 ID";
          item.append(note);
        }
      } else {
        state.classList.add("gaps-no-request");
        state.textContent = "未收到弹幕请求";
        if (hasRelatedAudit(row)) {
          const hint = document.createElement("span");
          hint.className = "gaps-request-note";
          hint.textContent = "宿主曾记录该播放器的弹幕接口";
          item.append(hint);
        }
      }
      if (row.play) {
        const at = document.createElement("time");
        at.className = "gaps-play-time";
        at.dateTime = new Date(row.play.at).toISOString();
        at.textContent = `开播 ${clock.format(row.play.at)}`;
        item.append(at);
      }
      return item;
    });
    container.replaceChildren(...children);
  }

  function renderAudit() {
    const filtered = audit.filter((row) => scope.value === "all" || row.related);
    visible = filtered.slice(0, maxRows);
    find(".gaps-columns").hidden = !visible.length;
    scope.disabled = !loaded;
    copy.disabled = !visible.length && !recent.length;
    auditSummary.dataset.state = status.dataset.state = loadError ? "warning" : "";
    if (loadError) {
      auditSummary.textContent = "读取失败";
      status.textContent = loadError + (visible.length ? " 下方保留上次读取的记录。" : "");
    } else if (pending) {
      auditSummary.textContent = "读取中";
      status.textContent = "正在读取宿主接口统计…";
    } else if (!visible.length) {
      auditSummary.textContent = "暂无记录";
      status.textContent = scope.value === "all" ? "宿主暂未记录未实现接口。" : "宿主暂未记录弹幕相关的未实现接口。";
    } else {
      auditSummary.textContent = `${filtered.length} 条记录`;
      const range = filtered.length > maxRows ? `显示最近 ${maxRows} 条，共 ${filtered.length} 条。` : "";
      status.textContent = `${range}统计可能包含升级前的调用。复制时会隐藏查询参数和密钥。`;
    }
    const children = visible.map((row) => {
      const item = document.createElement("li");
      const method = document.createElement("b");
      method.textContent = row.method;
      const path = document.createElement("code");
      path.textContent = row.path;
      const route = document.createElement("div");
      route.className = "gaps-route";
      route.append(method, path);
      const clients = document.createElement("span");
      clients.className = "gaps-clients";
      clients.textContent = row.clients;
      const last = document.createElement(row.lastAt ? "time" : "span");
      last.className = "gaps-last";
      if (row.lastAt) last.dateTime = new Date(row.lastAt).toISOString();
      last.textContent = row.lastAt ? dateFormat.format(row.lastAt) : "时间未记录";
      const count = document.createElement("span");
      count.className = "gaps-count";
      count.textContent = `共 ${row.count} 次`;
      item.append(route, clients, last, count);
      return item;
    });
    list.replaceChildren(...children);
  }

  async function loadAudit() {
    if (pending) return;
    pending = true;
    loadError = "";
    refresh.disabled = true;
    renderAudit();
    try {
      const response = await fetch(endpoint, {credentials: "same-origin", cache: "no-store"});
      if (response.status === 404) {
        throw new Error("当前 NovaEmby 版本或网关未提供接口统计。");
      }
      if (response.status === 401 || response.status === 403) {
        throw new Error("请重新登录 NovaEmby 管理员账号，再读取接口统计。");
      }
      if (!response.ok) throw new Error(`暂时无法读取宿主接口统计（HTTP ${response.status}）。`);
      const data = await response.json().catch(() => null);
      if (!Array.isArray(data?.items)) throw new Error("宿主接口统计返回的格式无法读取。");
      audit = data.items.map(auditEntry).filter(Boolean).sort((a, b) => b.lastAt - a.lastAt);
      loaded = true;
    } catch (error) {
      loadError = error instanceof TypeError ? "暂时无法连接 NovaEmby 读取接口统计。" : error.message;
    } finally {
      pending = false;
      refresh.disabled = false;
      renderPlayback();
      renderAudit();
    }
  }

  document.addEventListener("danmaku-diagnostic-error", () => {
    stale = true;
    find(".gaps-playback-empty").textContent = recent.length ? "刷新失败，以下为上次读取的记录。" : "暂时无法读取播放记录，请稍后刷新。";
    find(".gaps-playback-empty").hidden = false;
  });
  document.addEventListener("danmaku-diagnostic-snapshot", (event) => {
    const entries = event.detail?.entries;
    if (!Array.isArray(entries)) return;
    recent = summarizeRecent(entries);
    stale = false;
    find(".gaps-playback-empty").textContent = "暂无播放记录。开始播放影片后，可在这里查看弹幕请求状态。";
    renderPlayback();
    copy.disabled = !visible.length && !recent.length;
  });
  refresh.addEventListener("click", () => {
    document.dispatchEvent(new Event("danmaku-refresh-diagnostics"));
    loadAudit();
  });
  scope.addEventListener("change", renderAudit);
  copy.addEventListener("click", async () => {
    const report = ["NovaEmby 弹幕诊断", ...recent.map((row) =>
      `${row.client} · ${row.play ? `开播 ${dateFormat.format(row.play.at)} · ` : ""}${recentText(row)}`),
    "宿主未实现接口", ...visible.map((row) => `${row.method} ${row.path} · ${row.clients} · ${row.lastAt ? dateFormat.format(row.lastAt) : "时间未记录"} · 共 ${row.count} 次`)];
    if (!visible.length) report.push(status.textContent);
    const feedback = find(".gaps-copy-feedback");
    try {
      await navigator.clipboard.writeText(report.join("\n"));
      feedback.textContent = "诊断已复制。";
    } catch {
      const text = document.createElement("textarea");
      text.value = report.join("\n");
      text.readOnly = true;
      text.className = "visually-hidden";
      root.append(text);
      text.select();
      let copied = false;
      try { copied = document.execCommand("copy"); } catch {}
      text.remove();
      copy.focus();
      feedback.textContent = copied ? "诊断已复制。" : "浏览器没有授予复制权限。";
    }
    feedback.hidden = false;
  });

  loadAudit();
})();
