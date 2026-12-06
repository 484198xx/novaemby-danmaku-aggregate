const get = (id) => document.getElementById(id);
const source = get("probe-source");
const run = get("probe-run");
const result = get("probe-result");
const probeLog = get("probe-log");
const filter = get("log-filter");
const copy = get("copy");
const error = get("load-error");
if (window.self !== window.top) {
  document.documentElement.classList.add("embedded");
  document.querySelector(".page-title").classList.add("visually-hidden");
}
const time = new Intl.DateTimeFormat("zh-CN", {hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23"});
const fieldNames = {
  entry: "入口", client: "播放器", route: "接口", method: "方法", status: "HTTP",
  bytes: "字节", elapsedMs: "耗时(ms)", sourceOrdinal: "来源", sourceCount: "来源数",
  commentCount: "弹幕条数", inputCommentCount: "合并前条数", deduplicatedCommentCount: "去重条数",
  timeoutMs: "单次上游请求上限(ms)", budgetMs: "本阶段上限(ms)", error: "错误",
  failedSourceCount: "失败来源", unfinishedSourceCount: "未完成来源", successfulSourceCount: "成功来源",
  skippedSourceCount: "跳过来源", workerCount: "并行请求数", complete: "完整结果",
  mode: "策略", reason: "原因", outcome: "结果", matched: "已匹配", itemId: "媒体 ID",
  apiEnabled: "自定义 API", format: "格式", resultCount: "结果数", operation: "操作",
  seasonKnown: "有季号", episodeKnown: "有集号", timely: "按时完成", count: "数量",
};

let entries = [];
let entriesSignature = "";
let userGroups = [];
let sourceCount = -1;
let sourceOptions = "";
let probeRequest = "";
let testing = false;
let waiting;

const logList = get("entries");
const expandedUsers = new Set();
const expandedRequests = new Set();
const avatarLookups = new Map();
const failedAvatars = new Map();
const detailOnly = new Set(["userId", "userName", "device", "mediaTitle"]);
const summaryFields = new Set([...detailOnly, "client", "itemId", "method", "route"]);
const resultEvents = new Set(["media.result", "compat.comments.loaded", "probe.ok", "probe.empty"]);
const activityLabels = {
  "/match": "自动匹配弹幕",
  "/search/anime": "搜索作品",
  "/search/episodes": "搜索分集",
  "/bangumi/{animeId}": "读取分集目录",
  "/comment/{episodeId}": "获取分集弹幕",
  "/version": "探测弹幕接口",
  "/api/danmu-source/{key}/version": "探测弹幕接口",
};

function formattedFields(fields = {}, omitted = detailOnly) {
  return Object.entries(fields).filter(([name, value]) => !omitted.has(name) && value !== "" && value != null)
    .map(([name, value]) => {
      if (value === true) value = "是";
      if (value === false) value = "否";
      if (name === "mode") value = value === "merge" ? "合并" : "回退";
      if (name === "format" && value === "emby-json") value = "Emby 分组 JSON";
      return `${fieldNames[name] || name} ${value}`;
    }).join(" · ");
}

function visibleEntries() {
  return entries.filter((row) => !filter.value || row.requestId === filter.value);
}

function groupEntries(rows) {
  const requests = new Map();
  const titles = new Map();
  for (const row of rows) {
    if (!requests.has(row.requestId)) requests.set(row.requestId, []);
    requests.get(row.requestId).push(row);
    if (row.fields?.itemId && row.fields?.mediaTitle) titles.set(row.fields.itemId, row.fields.mediaTitle);
  }
  const users = new Map();
  const activities = [...requests].map(([id, steps]) => {
    const fields = Object.assign({}, ...steps.map((row) => row.fields));
    const first = steps[0];
    const last = steps.at(-1);
    const end = steps.find((row) => row.event === "request.end");
    const playing = first.event === "playback.started";
    const probe = steps.some((row) => row.event.startsWith("probe."));
    const system = probe || first.event.startsWith("plugin.");
    const kind = playing ? "开始播放" : probe ? "单源测试" : system ? first.message
      : fields.entry === "媒体服务器弹幕" ? "获取媒体弹幕"
        : activityLabels[fields.route] || "弹幕请求";
    const title = fields.mediaTitle || titles.get(fields.itemId) || (fields.itemId && `媒体 #${fields.itemId}`);
    const result = steps.findLast((row) => resultEvents.has(row.event));
    const comments = result?.fields?.commentCount;
    let outcome = "";
    if (end?.fields?.status >= 400) outcome = `HTTP ${end.fields.status}`;
    else if (typeof comments === "number") outcome = `${comments} 条弹幕`;
    else if (probe && last.event !== "probe.start") {
      const messages = { error: "测试失败", unmatched: "未匹配", matched: "读取中" };
      outcome = messages[last.event.slice(6)] || "";
    } else if (end) {
      const encoded = steps.findLast((row) => row.event === "compat.encode.ok");
      const size = encoded?.fields?.resultCount;
      outcome = typeof size === "number" ? `${size} 项结果` : `HTTP ${end.fields?.status}`;
    } else if (!playing && !system && first.event === "request.start") outcome = "处理中";
    return { id, steps, fields, at: first.at, kind, title, outcome, system, warning: end?.fields?.status >= 400 || isWarning(last) };
  }).reverse().sort((a, b) => Date.parse(b.at) - Date.parse(a.at));

  for (const activity of activities) {
    const {fields, system} = activity;
    const id = system ? "" : fields.userId || "";
    const key = system ? "system" : id ? `user:${id}` : "unknown";
    if (!users.has(key)) users.set(key, {key, id, name: "", activities: []});
    const user = users.get(key);
    if (id && !user.name) user.name = fields.userName || "";
    user.activities.push(activity);
  }
  for (const user of users.values()) {
    if (!user.name) user.name = user.id ? `用户 #${user.id}` : user.key === "system" ? "系统与测试" : "未识别用户";
  }
  const rank = (user) => user.id ? 0 : user.key === "unknown" ? 1 : 2;
  return [...users.values()].sort((a, b) => rank(a) - rank(b));
}

function isWarning(row) {
  return /error|failed|missing|unmatched|unauthorized|invalid|denied/.test(row.event) || row.fields?.status >= 400;
}

function element(tag, className, content) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (content) node.textContent = content;
  return node;
}

function logTime(at, className) {
  const node = element("time", className, time.format(new Date(at)));
  node.dateTime = at;
  return node;
}

function activitySteps(activity) {
  const steps = element("ol", "log-steps");
  for (const row of activity.steps) {
    const item = document.createElement("li");
    item.className = "entry";
    if (isWarning(row)) item.dataset.state = "warning";
    const content = element("div", "entry-content");
    content.append(element("p", "entry-message", row.message));
    const details = formattedFields(row.fields, summaryFields);
    if (details) content.append(element("p", "entry-details", details));
    item.append(logTime(row.at, "entry-meta"), content);
    steps.append(item);
  }
  return steps;
}

function avatarURL(id) {
  const cached = avatarLookups.get(id);
  if (cached?.expires > Date.now()) return cached.promise;
  const promise = fetch(`/api/v1/admin/users/${id}`, {
    credentials: "same-origin", headers: {Accept: "application/json"}, signal: AbortSignal.timeout(4500),
  }).then(async (response) => {
    if (response.status === 404) return `/Users/${id}/Images/Primary?maxWidth=96`;
    if (!response.ok) return "";
    const user = await response.json();
    return user?.avatarTag ? `/api/v1/users/${id}/avatar?tag=${encodeURIComponent(user.avatarTag)}` : "";
  }).catch(() => "");
  if (avatarLookups.size >= 240) avatarLookups.delete(avatarLookups.keys().next().value);
  avatarLookups.set(id, {promise, expires: Date.now() + 60_000});
  return promise;
}

function userAvatar(user) {
  const avatar = element("span", "log-avatar", user.id ? Array.from(user.name)[0] : user.key === "system" ? "系" : "?");
  avatar.setAttribute("aria-hidden", "true");
  if (!/^[a-z\d_-]{1,160}$/i.test(user.id) || user.id === "0") return avatar;
  avatarURL(user.id).then((url) => {
    if (!url || !avatar.isConnected || (failedAvatars.get(url) || 0) > Date.now()) return;
    const image = new Image();
    image.alt = "";
    image.decoding = "async";
    image.addEventListener("error", () => {
      if (failedAvatars.size >= 240) failedAvatars.delete(failedAvatars.keys().next().value);
      failedAvatars.set(url, Date.now() + 60_000);
      image.remove();
    }, {once: true});
    image.addEventListener("load", () => avatar.classList.add("has-image"), {once: true});
    image.src = url;
    avatar.append(image);
  });
  return avatar;
}

function activityDisclosure(activity, filtered) {
  const {id, kind, title, fields, at, outcome, warning} = activity;
  const details = element("details", "log-request");
  details.dataset.requestId = id;
  details.open = filtered || expandedRequests.has(id);
  const summary = element("summary", "log-request-summary");
  const content = element("span", "log-description");
  content.append(element("strong", "", [kind, title].filter(Boolean).join(" · ")));
  const route = [fields.method, fields.route].filter(Boolean).join(" ");
  content.append(element("small", "log-meta", [`#${id}`, fields.client, fields.device, route].filter(Boolean).join(" · ")));
  const result = element("span", warning ? "log-meta log-warning" : "log-meta", outcome);
  summary.append(content, result, logTime(at, "log-time"));
  details.append(summary, activitySteps(activity));
  return details;
}

function renderLogs() {
  const picked = filter.value;
  const wasFiltered = logList.dataset.filtered === "true";
  const focused = logList.contains(document.activeElement) ? document.activeElement : null;
  const focusedGroup = focused?.closest(".log-user")?.dataset.userKey;
  const focusedRequest = focused?.closest(".log-request")?.dataset.requestId;
  if (!wasFiltered) {
    expandedUsers.clear();
    expandedRequests.clear();
    for (const item of logList.querySelectorAll(".log-user[open]")) expandedUsers.add(item.dataset.userKey);
    for (const item of logList.querySelectorAll(".log-request[open]")) expandedRequests.add(item.dataset.requestId);
  }
  logList.dataset.filtered = String(Boolean(picked));
  const rows = document.createDocumentFragment();
  const nameCounts = new Map();
  for (const user of userGroups) {
    if (user.id) nameCounts.set(user.name, (nameCounts.get(user.name) || 0) + 1);
  }
  let focusTarget;
  for (const user of userGroups) {
    const activities = picked ? user.activities.filter((activity) => activity.id === picked) : user.activities;
    if (!activities.length) continue;
    const latest = activities[0];
    const group = element("details", "log-user");
    group.dataset.userKey = user.key;
    group.open = Boolean(picked) || expandedUsers.has(user.key);
    const summary = element("summary", "log-user-summary");
    const description = element("span", "log-description");
    const recent = [latest.kind, latest.title, latest.fields.client, latest.outcome].filter(Boolean).join(" · ");
    const name = element("strong", "", user.name);
    if (user.id && nameCounts.get(user.name) > 1) name.append(element("span", "log-account-id", ` · #${user.id}`));
    description.append(name, element("small", "log-meta", recent));
    summary.append(userAvatar(user), description, element("span", "log-user-count", `${activities.length} 条活动`),
      logTime(latest.at, "log-time"));
    group.append(summary);
    const list = element("ul", "log-activities");
    for (const activity of activities) {
      const item = document.createElement("li");
      const disclosure = activityDisclosure(activity, Boolean(picked));
      item.append(disclosure);
      list.append(item);
      if (focusedRequest === activity.id) focusTarget = disclosure.firstElementChild;
    }
    if (focusedGroup === user.key && !focusedRequest) focusTarget = summary;
    group.append(list);
    const item = document.createElement("li");
    item.append(group);
    rows.append(item);
  }
  logList.replaceChildren(rows);
  focusTarget?.focus({preventScroll: true});
  const count = userGroups.reduce((total, user) => total + user.activities.length, 0);
  const users = userGroups.filter((user) => user.id).length;
  get("entries-total").textContent = picked ? `1 / ${count} 条活动`
    : [users ? `${users} 位用户` : "", `${count} 条活动`].filter(Boolean).join(" · ");
  get("empty").hidden = count > 0;
  copy.disabled = !count;
}

function renderSnapshot(snapshot) {
  const newSignature = JSON.stringify(snapshot.entries);
  if (entriesSignature !== newSignature) {
    entriesSignature = newSignature;
    entries = snapshot.entries;
    userGroups = groupEntries(entries);
    const previous = filter.value;
    const options = userGroups.map((user) => {
      const group = document.createElement("optgroup");
      group.label = user.name;
      for (const {id, kind} of user.activities) group.append(new Option(`#${id} · ${kind}`, id));
      return group;
    });
    filter.replaceChildren(new Option("全部活动", ""), ...options);
    if ([...filter.options].some((option) => option.value === previous)) filter.value = previous;
    filter.disabled = !userGroups.length;
    renderLogs();
  }

  const labels = snapshot.sourceLabels || [];
  const signature = JSON.stringify(labels);
  if (sourceCount !== snapshot.sourceCount || sourceOptions !== signature) {
    sourceCount = snapshot.sourceCount;
    sourceOptions = signature;
    const currentSource = Number(source.value);
    const choices = Array.from({length: sourceCount}, (_, i) => {
      const ordinal = i + 1;
      const name = labels[i] ? `${ordinal}. ${labels[i]}` : `第 ${ordinal} 个源`;
      return new Option(name, String(ordinal));
    });
    source.replaceChildren(...(choices.length ? choices : [new Option("尚未配置弹幕源", "")]));
    if (currentSource > 0 && currentSource <= choices.length) source.value = String(currentSource);
  }
  source.disabled = run.disabled = !sourceCount || testing;
  probeLog.hidden = !entries.some((row) => row.requestId === probeRequest);
  get("api-status").textContent = snapshot.publicEnabled ? "内网免密钥已开启" : snapshot.apiEnabled ? "已配置密钥" : "选填";
  const publicHint = get("public-hint");
  if (publicHint) {
    publicHint.hidden = !snapshot.publicEnabled;
    if (snapshot.publicEnabled) get("public-url").textContent = `${location.origin}/api/danmu-source`;
  }
  document.dispatchEvent(new CustomEvent("danmaku-diagnostic-snapshot", {detail: {entries}}));
}

async function getJSON(endpoint, options) {
  const response = await fetch(endpoint, {credentials: "same-origin", cache: "no-store", ...options});
  if (response.status === 401 || response.status === 403) throw new Error("请重新登录 NovaEmby 管理员账号后再试。");
  const data = await response.json().catch(() => null);
  if (!response.ok || !data) throw new Error(data?.error || `请求失败（HTTP ${response.status}）。`);
  return data;
}

function reload() {
  if (waiting) return waiting;
  waiting = getJSON("./logs").then((snapshot) => {
    renderSnapshot(snapshot);
    error.hidden = true;
  }).catch((failure) => {
    error.textContent = failure.message;
    error.hidden = false;
  }).finally(() => {
    waiting = null;
  });
  return waiting;
}

document.addEventListener("danmaku-refresh-diagnostics", reload);
document.addEventListener("source-settings-saved", async () => {
  if (waiting) await waiting;
  await reload();
});
filter.addEventListener("change", renderLogs);
probeLog.addEventListener("click", () => {
  get("request-logs").open = true;
  filter.value = probeRequest;
  renderLogs();
  filter.focus();
});
get("probe-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const ordinal = Number(source.value);
  if (testing || ordinal < 1) return;
  testing = true;
  source.disabled = run.disabled = true;
  run.textContent = "测试中…";
  result.hidden = true;
  probeRequest = "";
  probeLog.hidden = true;
  try {
    const csrfCookie = document.cookie.match(/(?:^|;\s*)nova_csrf=([^;]+)/);
    const csrf = csrfCookie ? decodeURIComponent(csrfCookie[1]) : "";
    const data = await getJSON("./probe", {
      method: "POST",
      headers: {"Content-Type": "application/json", "X-Nova-CSRF": csrf},
      body: JSON.stringify({sourceOrdinal: ordinal, fileName: get("probe-title-input").value.trim()}),
    });
    result.textContent = `来源 ${ordinal} · ${data.message}${data.commentCount ? ` 共 ${data.commentCount} 条。` : ""} 请求 #${data.requestId}`;
    result.dataset.state = data.outcome === "ok" ? "success" : "warning";
    probeRequest = data.requestId;
  } catch (failure) {
    result.textContent = failure.message;
    result.dataset.state = "warning";
  } finally {
    testing = false;
    source.disabled = run.disabled = !Number(source.value);
    run.textContent = "测试弹幕源";
    result.hidden = false;
    if (waiting) await waiting;
    await reload();
  }
});

copy.addEventListener("click", async () => {
  const content = visibleEntries().map((row) => {
    const details = formattedFields(row.fields);
    return [row.at, `#${row.requestId}`, row.message, details].filter(Boolean).join("  ");
  }).join("\n");
  try {
    if (!navigator.clipboard) throw new Error("clipboard unavailable");
    await navigator.clipboard.writeText(content);
    get("copy-status").textContent = "日志已复制";
    copy.textContent = "已复制";
  } catch {
    const link = document.createElement("a");
    const blob = URL.createObjectURL(new Blob([content], {type: "text/plain;charset=utf-8"}));
    link.href = blob;
    link.download = "NovaEmby-弹幕诊断.txt";
    link.click();
    setTimeout(() => URL.revokeObjectURL(blob), 1000);
    get("copy-status").textContent = "日志已下载";
    copy.textContent = "已下载";
  }
  setTimeout(() => { copy.textContent = "复制日志"; }, 2000);
});

reload();
setInterval(() => { if (!document.hidden) reload(); }, 5000);
