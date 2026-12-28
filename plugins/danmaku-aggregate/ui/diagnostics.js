const get = (id) => document.getElementById(id);
const source = get("probe-source");
const run = get("probe-run");
const result = get("probe-result");
const probeLog = get("probe-log");
const copy = get("copy");
const error = get("load-error");
if (window.self !== window.top) document.documentElement.classList.add("embedded");
const time = new Intl.DateTimeFormat("zh-CN", {hour: "2-digit", minute: "2-digit", second: "2-digit", hourCycle: "h23"});
const number = new Intl.NumberFormat("zh-CN");
const seconds = new Intl.NumberFormat("zh-CN", {maximumFractionDigits: 2});
const fieldNames = {
  entry: "入口", client: "播放器", route: "接口", method: "方法", status: "HTTP",
  bytes: "字节", elapsedMs: "耗时(ms)", sourceOrdinal: "来源", sourceCount: "来源数",
  commentCount: "弹幕条数", inputCommentCount: "合并前条数", deduplicatedCommentCount: "去重条数",
  upstreamCommentCount: "上游有效条数",
  sharedRequestId: "发起查询的请求编号",
  timeoutMs: "单次上游请求上限(ms)", budgetMs: "本阶段上限(ms)", error: "错误",
  failedSourceCount: "失败来源", unfinishedSourceCount: "未完成来源", successfulSourceCount: "成功来源",
  skippedSourceCount: "跳过来源", workerCount: "并行请求数", complete: "完整结果",
  mode: "策略", reason: "原因", outcome: "结果", matched: "已匹配", itemId: "媒体 ID",
  apiEnabled: "自定义 API", format: "格式", resultCount: "结果数", operation: "操作",
  seasonKnown: "有季号", episodeKnown: "有集号", timely: "按时完成", count: "数量",
};
const modeLabels = {merge: "合并去重", fallback: "优先级回退", progressive: "快速聚合"};

let entries = [];
let entriesSignature = "";
let userGroups = [];
let sourceCount = -1;
let sourceOptions = "";
let probeRequest = "";
let testing = false;
let waiting;

const logList = get("entries");
const userList = get("log-users");
const userSelect = get("log-user-select");
const logWorkspace = get("log-workspace");
const logDetail = get("log-detail");
const logStartup = get("log-startup");
const historySearch = get("history-search");
const historyIssues = get("history-issues");
const historyPageSize = 8;
let historyPage = 0;
let selectedUserKey = "";
let selectedRequestID = "";
const avatarLookups = new Map();
const failedAvatars = new Map();
const detailOnly = new Set(["userId", "userName", "device", "mediaTitle"]);
const timelineOmissions = new Set([...detailOnly, "entry", "client", "itemId", "method", "route"]);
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
      if (name === "mode" && Object.hasOwn(modeLabels, value)) value = modeLabels[value];
      if (name === "format" && value === "emby-json") value = "Emby 分组 JSON";
      return `${fieldNames[name] || name} ${value}`;
    }).join(" · ");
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
    const ownerID = steps.find((row) => row.event === "aggregate.shared.wait")?.fields?.sharedRequestId;
    const querySteps = requests.get(ownerID) || steps;
    const partial = querySteps.some((row) => row.event === "aggregate.completed" && row.fields?.complete === false);
    let outcome = "";
    if (end?.fields?.status >= 400) outcome = `HTTP ${end.fields.status}`;
    else if (typeof comments === "number") outcome = `${partial ? "部分失败 · " : ""}${number.format(comments)} 条弹幕`;
    else if (probe && last.event !== "probe.start") {
      const messages = { error: "测试失败", unmatched: "未匹配", matched: "读取中" };
      outcome = messages[last.event.slice(6)] || "";
    } else if (end) {
      const encoded = steps.findLast((row) => row.event === "compat.encode.ok");
      const size = encoded?.fields?.resultCount;
      outcome = typeof size === "number" ? `${size} 项结果` : `HTTP ${end.fields?.status}`;
    } else if (!playing && !system && first.event === "request.start") outcome = "处理中";
    const warning = end?.fields?.status >= 400 || isWarning(last) || partial;
    const state = warning ? "warning" : comments > 0 ? "success" : "muted";
    return { id, steps, fields, at: first.at, kind, title, outcome, end, playing, system, state };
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

function duration(ms) {
  if (!Number.isFinite(ms)) return "";
  return ms >= 1000 ? `${seconds.format(ms / 1000)} 秒` : `${number.format(ms)} 毫秒`;
}

function sourceResults(steps, finished) {
  const results = new Map();
  for (const {event, fields = {}, message} of steps) {
    const ordinal = fields.sourceOrdinal;
    if (!Number.isInteger(ordinal) || ordinal < 1 ||
        !/^(aggregate\.(fallback|match|comments|source)\.|source\.comments\.sampled$|probe\.|compat\.source\.)/.test(event)) continue;
    if (!results.has(ordinal)) results.set(ordinal, {ordinal, label: "等待中", state: "muted", notes: []});
    const item = results.get(ordinal);
    const count = fields.commentCount;
    switch (event) {
    case "aggregate.match.started":
      item.label = "正在匹配";
      break;
    case "aggregate.match.result":
      item.label = fields.matched ? "已匹配" : "未匹配";
      item.matchTime = fields.elapsedMs;
      break;
    case "aggregate.comments.started":
    case "probe.matched":
      item.label = "正在读取";
      break;
    case "aggregate.comments.result":
    case "probe.ok":
    case "probe.empty":
      item.label = count > 0 ? `${number.format(count)} 条弹幕` : "无弹幕";
      item.state = count > 0 ? "success" : "muted";
      item.readTime = fields.elapsedMs;
      break;
    case "aggregate.fallback.selected":
      item.notes.push("已采用");
      break;
    case "aggregate.match.error":
    case "aggregate.comments.error":
    case "aggregate.source.skipped":
    case "compat.source.failed":
    case "probe.error":
      item.label = event === "aggregate.source.skipped" ? "排队结束"
        : event === "aggregate.match.error" ? "匹配失败" : event === "aggregate.comments.error" ? "读取失败" : "查询失败";
      item.state = "warning";
      item.failure = fields.error || fields.reason || message;
      item.readTime = fields.elapsedMs;
      break;
    case "source.comments.sampled":
      item.notes.push(`从 ${number.format(fields.upstreamCommentCount)} 条抽样`);
      break;
    case "probe.unmatched":
      item.label = "未匹配";
      item.readTime = fields.elapsedMs;
      break;
    case "compat.source.ok":
      item.label = `${number.format(fields.resultCount)} 项结果`;
      item.readTime = fields.elapsedMs;
      break;
    }
  }
  return [...results.values()].sort((a, b) => a.ordinal - b.ordinal).map((item) =>
    finished && ["等待中", "正在匹配", "已匹配", "正在读取"].includes(item.label)
      ? {...item, label: "未完成", state: "warning"} : item);
}

function requestBody(activity, timelineOpen) {
  const {steps, fields, end} = activity;
  const body = element("div", "log-request-body");
  const facts = element("div", "log-request-facts");
  const events = new Map(steps.map((row) => [row.event, row]));
  const shared = events.get("aggregate.shared.wait");
  const ownerID = shared?.fields?.sharedRequestId;
  const owner = ownerID && ownerID !== activity.id ? findRequest(ownerID) : null;
  const sourceActivity = owner?.activity || activity;
  const sourceSteps = sourceActivity.steps;
  const probeEnd = steps.findLast((row) => /^probe\.(ok|empty|unmatched|error)$/.test(row.event));
  const cacheWrite = events.get("aggregate.cache.write")?.fields;
  const mode = sourceSteps.find((row) => row.event === "aggregate.started" || row.event === "aggregate.completed")?.fields?.mode;
  const elapsed = end?.fields?.elapsedMs ?? probeEnd?.fields?.elapsedMs;
  const skipped = sourceSteps.findLast((row) => row.event === "aggregate.fallback.selected")?.fields?.skippedSourceCount;
  const cache = events.has("aggregate.cache.hit") ? "命中缓存"
    : events.has("aggregate.cache.disabled") ? "已关闭"
      : cacheWrite?.outcome === "stored" ? "已写缓存"
        : events.has("aggregate.cache.skipped") ? "结果未缓存"
          : !shared && events.has("aggregate.cache.miss") ? "未命中缓存" : "";
  for (const [label, value] of [
    ["响应", end?.fields?.status && `HTTP ${end.fields.status}`],
    ["耗时", duration(elapsed)],
    ["策略", Object.hasOwn(modeLabels, mode) ? modeLabels[mode] : ""],
    ["查询", shared && "共用同片查询"],
    ["缓存", cache],
    ["来源", steps[0].event === "plugin.start" && Number.isInteger(fields.sourceCount) && `${fields.sourceCount} 个已配置`],
  ]) {
    if (!value) continue;
    const fact = element("span", "log-fact");
    fact.append(element("small", "log-fact-label", label), element("strong", "", value));
    facts.append(fact);
  }
  if (facts.childElementCount) body.append(facts);

  if (shared) {
    if (owner) {
      const link = element("button", "log-related-link", `查看发起请求 #${ownerID}`);
      link.type = "button";
      link.addEventListener("click", () => openRequest(ownerID));
      body.append(link);
    } else {
      const note = ownerID ? `发起请求 #${ownerID} 已不在当前日志中。`
        : "这条记录未关联发起请求，可查看同一分集较早的弹幕请求。";
      body.append(element("p", "log-request-note", note));
    }
  }

  const aggregateFinished = sourceSteps.some((row) => row.event === "aggregate.completed" || row.event === "aggregate.failed");
  const requestFinished = !owner && mode !== "progressive" && (end || probeEnd);
  const sources = sourceResults(sourceSteps, Boolean(aggregateFinished || requestFinished));
  if (sources.length) {
    const list = element("ul", "log-source-results");
    list.setAttribute("aria-label", "弹幕来源结果");
    const durations = sources.map(({matchTime, readTime}) => {
      const times = [matchTime, readTime].filter(Number.isFinite);
      return times.length ? times.reduce((total, ms) => total + ms, 0) : null;
    });
    const longest = Math.max(...durations);
    const compare = longest > 0 && durations.filter(Number.isFinite).length > 1;
    for (const [index, item] of sources.entries()) {
      const row = element("li", "log-source-result");
      row.append(element("span", "log-source-name", `来源 ${item.ordinal}`));
      const status = element("span", "log-source-state", item.label);
      status.dataset.state = item.state;
      row.append(status);
      const elapsed = durations[index];
      if (elapsed !== null) {
        if (compare) {
          const meter = element("meter", "log-source-meter");
          meter.dataset.state = item.state;
          meter.setAttribute("aria-hidden", "true");
          meter.max = longest;
          meter.value = elapsed;
          meter.title = "匹配和读取用时，按本次最慢的来源对比";
          row.append(meter);
        }
        row.append(element("span", "log-source-time", duration(elapsed)));
      }
      const detail = [item.failure, ...item.notes].filter(Boolean).join(" · ");
      if (detail) row.append(element("small", "log-source-note", detail));
      list.append(row);
    }
    const heading = element("h4", "log-source-heading", owner ? "共用查询的来源结果" : "来源结果");
    if (compare) heading.append(element("span", "detail-status", "匹配与读取耗时"));
    body.append(heading, list);
  }
  const sourceFailure = sources.some((item) => item.state === "warning");
  const warning = !shared && !sourceFailure && steps.findLast((row) => row.event !== "request.end" && isWarning(row));
  const pending = sourceSteps.findLast((row) => row.event === "aggregate.failed")?.fields?.unfinishedSourceCount;
  const note = skipped > 0 ? `已跳过 ${skipped} 个后续来源`
    : pending > 0 ? `${pending} 个来源未在请求时限内完成`
      : warning?.message;
  if (note) {
    const line = element("p", "log-request-note", note);
    if (pending > 0 || warning) line.dataset.state = "warning";
    body.append(line);
  }

  const actions = element("div", "log-detail-actions");
  if (steps.length > 1) {
    const timeline = element("details", "log-timeline");
    timeline.open = timelineOpen;
    const toggle = element("summary", "", "完整时间线");
    toggle.append(element("span", "log-timeline-count", `${steps.length} 步`));
    timeline.append(toggle, activitySteps(activity));
    actions.append(timeline);
  }
  const copyOne = element("button", "log-copy-one", "复制本条");
  copyOne.type = "button";
  copyOne.addEventListener("click", () => copyEntries(steps, copyOne, "复制本条"));
  actions.append(copyOne);
  body.append(actions);
  return body;
}

function activitySteps(activity) {
  const steps = element("ol", "log-steps");
  for (const row of activity.steps) {
    const item = document.createElement("li");
    item.className = "entry";
    if (isWarning(row)) item.dataset.state = "warning";
    const content = element("div", "entry-content");
    content.append(element("p", "entry-message", row.message));
    const details = formattedFields(row.fields, timelineOmissions);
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
  if (user.id) avatar.dataset.tone = String(Array.from(user.id).reduce((n, ch) => (31 * n + ch.charCodeAt(0)) % 4, 0));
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

function accountItem(user, active, duplicateName) {
  const item = document.createElement("li");
  const button = element("button", "log-account");
  button.type = "button";
  button.dataset.userKey = user.key;
  button.setAttribute("aria-pressed", String(active));
  const identity = element("span", "log-account-name");
  button.title = user.name;
  const count = `${number.format(user.activities.length)} 条活动`;
  const detail = duplicateName ? `#${user.id} · ${count}` : count;
  identity.append(element("strong", "", user.name), element("small", "", detail));
  button.append(userAvatar(user), identity);
  item.append(button);
  return item;
}

function logOutcome(activity) {
  const result = element("span", "log-outcome", activity.outcome);
  result.dataset.state = activity.state;
  return result;
}

function groupedHistory(activities) {
  const groups = new Map();
  const query = historySearch.value.trim().toLocaleLowerCase();
  const requestID = /^#(\d+)$/.exec(query)?.[1];
  for (const activity of activities) {
    const itemId = !activity.system && activity.fields.itemId;
    const key = itemId ? `media:${itemId}` : `request:${activity.id}`;
    if (!groups.has(key)) groups.set(key, {key, itemId, activities: []});
    groups.get(key).activities.push(activity);
  }
  const titleCounts = new Map();
  for (const group of groups.values()) {
    const latest = group.activities[0];
    const mediaRequest = group.activities.find((activity) => !activity.playing);
    group.title = mediaRequest?.title || latest.title || latest.kind;
    if (group.itemId) titleCounts.set(group.title, (titleCounts.get(group.title) || 0) + 1);
    group.primary = requestID ? group.activities.find((activity) =>
      activity.id === requestID && (!historyIssues.checked || activity.state === "warning"))
      : historyIssues.checked ? group.activities.find((activity) => activity.state === "warning")
        : mediaRequest || latest;
  }
  for (const group of groups.values()) {
    if (group.itemId && titleCounts.get(group.title) > 1) group.mediaLabel = `媒体 #${group.itemId}`;
  }
  return [...groups.values()].filter((group) => group.primary &&
    (!query || requestID || group.activities.some((activity) =>
      (activity.title || activity.kind).toLocaleLowerCase().includes(query))));
}

function activityItem(group, active) {
  const {id, kind, fields, at, outcome, state} = group.primary;
  const item = document.createElement("li");
  const button = element("button", "log-activity");
  button.type = "button";
  button.dataset.groupKey = group.key;
  button.dataset.requestId = id;
  button.dataset.state = state;
  button.setAttribute("aria-pressed", String(active));
  const description = element("span", "log-description");
  description.append(element("strong", "", group.title));
  button.title = group.title;
  const context = [group.mediaLabel, group.activities.length > 1 ? `${number.format(group.activities.length)} 条活动` : group.title !== kind && kind,
    fields.client].filter(Boolean).join(" · ");
  if (context) description.append(element("small", "log-meta", context));
  const meta = element("span", "log-activity-meta");
  if (outcome) meta.append(logOutcome(group.primary));
  meta.append(logTime(at, "log-time"));
  button.append(description, meta);
  item.append(button);
  return item;
}

function renderDetail(activity, group) {
  const retainedTimeline = logDetail.dataset.requestId === activity.id && logDetail.querySelector(".log-timeline")?.open;
  logDetail.dataset.requestId = activity.id;
  const {title, kind, fields, id, outcome} = activity;
  const back = element("button", "log-back", "返回活动");
  back.type = "button";
  back.addEventListener("click", () => {
    logWorkspace.dataset.view = "list";
    logList.querySelector('[aria-pressed="true"]')?.focus();
  });
  const heading = element("div", "log-detail-heading");
  const label = element("h3", "", group.title || title || kind);
  label.id = "log-detail-title";
  label.tabIndex = -1;
  heading.append(label);
  if (outcome) heading.append(logOutcome(activity));
  const route = [fields.method, fields.route].filter(Boolean).join(" ");
  const meta = [title && kind, fields.client, fields.device, route, `#${id}`].filter(Boolean).join(" · ");
  const context = element("p", "log-detail-meta");
  context.append(element("span", "", meta), logTime(activity.at, "log-time"));
  heading.append(context);
  logDetail.replaceChildren(back, heading);
  if (group.activities.length > 1) {
    const picker = element("label", "log-record-picker");
    const select = element("select");
    select.id = "log-related-entry";
    for (const item of group.activities) {
      const label = [time.format(new Date(item.at)), item.kind, item.outcome, `#${item.id}`].filter(Boolean).join(" · ");
      select.append(new Option(label, item.id));
    }
    select.value = activity.id;
    select.addEventListener("change", () => {
      selectedUserKey = userSelect.value;
      selectedRequestID = select.value;
      renderLogs();
    });
    picker.append(element("small", "", "单次记录"), select);
    logDetail.append(picker);
  }
  logDetail.append(requestBody(activity, retainedTimeline));
}

function renderLogs({resetHistory = false} = {}) {
  const focused = logWorkspace.contains(document.activeElement) ? document.activeElement : null;
  const userKey = focused?.dataset.userKey;
  const groupKey = focused?.dataset.groupKey;
  const control = focused?.closest("#log-detail") && [".log-back", ".log-timeline > summary", ".log-copy-one", ".log-related-link", "#log-detail-title", "#log-related-entry"]
    .find((selector) => focused.matches(selector));
  const historyOffset = resetHistory ? 0 : logList.scrollTop;
  const peopleOffset = userList.scrollLeft;
  const peopleTop = userList.scrollTop;
  const count = userGroups.reduce((total, user) => total + user.activities.length, 0);
  const sole = count === 1 ? userGroups[0].activities[0] : null;
  const startup = sole?.steps.length === 1 && sole.steps[0].event === "plugin.start";
  get("entries-total").textContent = count && !startup ? `${number.format(count)} 条活动` : "";
  get("empty").hidden = count > 0;
  copy.disabled = !count;
  logStartup.hidden = !startup;
  logWorkspace.hidden = !count || startup;
  if (startup) {
    const configured = sole.fields.sourceCount;
    const facts = [Number.isInteger(configured) && `启动时有 ${configured} 个来源`,
      typeof sole.fields.apiEnabled === "boolean" && `手动接入${sole.fields.apiEnabled ? "已开启" : "未开启"}`].filter(Boolean);
    logStartup.replaceChildren(element("strong", "", "插件已启动"),
      element("small", "", facts.join(" · ")), logTime(sole.at, "log-time"));
  }
  if (logWorkspace.hidden) return;

  const selectedUser = userGroups.find((user) => user.key === selectedUserKey);
  const currentUser = selectedUser || userGroups[0];
  if (selectedUserKey && !selectedUser) {
    historyPage = 0;
    selectedRequestID = "";
    historySearch.value = "";
    historyIssues.checked = false;
  }
  selectedUserKey = currentUser.key;
  const groups = groupedHistory(currentUser.activities);
  const selectedIndex = groups.findIndex((group) => group.activities.some((item) => item.id === selectedRequestID));
  const pageCount = Math.max(1, Math.ceil(groups.length / historyPageSize));
  if (selectedIndex >= 0) historyPage = Math.floor(selectedIndex / historyPageSize);
  historyPage = Math.max(0, Math.min(historyPage, pageCount - 1));
  const page = groups.slice(historyPage * historyPageSize, (historyPage + 1) * historyPageSize);
  const activeGroup = groups[selectedIndex] || page[0];
  const activity = activeGroup?.activities.find((item) => item.id === selectedRequestID) || activeGroup?.primary;
  if (selectedIndex < 0) {
    selectedRequestID = "";
    logWorkspace.dataset.view = "list";
  }
  get("history-controls").hidden = currentUser.activities.length <= historyPageSize && !historySearch.value && !historyIssues.checked;
  get("history-empty").hidden = groups.length > 0;
  get("history-pages").hidden = pageCount <= 1;
  const position = get("history-position");
  const pageLabel = `${historyPage + 1} / ${pageCount}`;
  if (position.textContent !== pageLabel) position.textContent = pageLabel;
  get("history-prev").disabled = historyPage === 0;
  get("history-next").disabled = historyPage + 1 === pageCount;
  const nameCounts = new Map();
  for (const user of userGroups) {
    if (user.id) nameCounts.set(user.name, (nameCounts.get(user.name) || 0) + 1);
  }
  const duplicate = (user) => user.id && nameCounts.get(user.name) > 1;
  userList.replaceChildren(...userGroups.map((user) => accountItem(user, user === currentUser, duplicate(user))));
  userSelect.replaceChildren(...userGroups.map((user) => {
    const name = duplicate(user) ? `${user.name} · #${user.id}` : user.name;
    return new Option(`${name} · ${number.format(user.activities.length)} 条`, user.key);
  }));
  userSelect.value = currentUser.key;
  get("log-active-avatar").replaceChildren(userAvatar(currentUser));
  logList.replaceChildren(...page.map((group) => activityItem(group, group === activeGroup)));
  logDetail.hidden = !activity;
  if (activity) renderDetail(activity, activeGroup);
  logList.scrollTop = historyOffset;
  userList.scrollLeft = peopleOffset;
  userList.scrollTop = peopleTop;
  const focusTarget = userKey ? [...userList.querySelectorAll(".log-account")].find((button) => button.dataset.userKey === userKey)
    : groupKey ? [...logList.querySelectorAll(".log-activity")].find((button) => button.dataset.groupKey === groupKey)
      : control && logDetail.querySelector(control);
  if (focusTarget?.getClientRects().length) focusTarget.focus({preventScroll: true});
}

function selectRequest(userKey, requestID) {
  const resetHistory = userSelect.value !== userKey;
  selectedUserKey = userKey;
  selectedRequestID = requestID;
  logWorkspace.dataset.view = "detail";
  renderLogs({resetHistory});
  if (logDetail.querySelector(".log-back").getClientRects().length) {
    get("log-detail-title").focus();
  }
}

function findRequest(id) {
  for (const user of userGroups) {
    const activity = user.activities.find((item) => item.id === id);
    if (activity) return {user, activity};
  }
  return null;
}

function openRequest(id) {
  const match = findRequest(id);
  if (!match) return;
  historySearch.value = "";
  historyIssues.checked = false;
  selectRequest(match.user.key, id);
  logList.querySelector('[aria-pressed="true"]')?.scrollIntoView({block: "nearest", inline: "nearest"});
  const title = get("log-detail-title");
  title.scrollIntoView({block: "nearest"});
  title.focus({preventScroll: true});
}

function selectUser(userKey) {
  selectedUserKey = userKey;
  historySearch.value = "";
  historyIssues.checked = false;
  refreshHistory();
}

function refreshHistory(page = 0) {
  historyPage = page;
  selectedRequestID = "";
  logWorkspace.dataset.view = "list";
  renderLogs({resetHistory: true});
}

historySearch.addEventListener("input", () => refreshHistory());
historyIssues.addEventListener("change", () => refreshHistory());
for (const [id, increment] of [["history-prev", -1], ["history-next", 1]]) {
  get(id).addEventListener("click", (event) => {
    refreshHistory(historyPage + increment);
    if (event.currentTarget.disabled) logList.querySelector(".log-activity")?.focus();
  });
}

userSelect.addEventListener("change", () => selectUser(userSelect.value));
userList.addEventListener("click", (event) => {
  const button = event.target.closest(".log-account");
  if (button && button.getAttribute("aria-pressed") === "false") selectUser(button.dataset.userKey);
});

logList.addEventListener("click", (event) => {
  const button = event.target.closest(".log-activity");
  if (!button) return;
  const user = userList.querySelector('[aria-pressed="true"]');
  selectRequest(user.dataset.userKey, button.dataset.requestId);
});

function renderSnapshot(snapshot) {
  const newSignature = JSON.stringify(snapshot.entries);
  if (entriesSignature !== newSignature) {
    entriesSignature = newSignature;
    entries = snapshot.entries;
    userGroups = groupEntries(entries);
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
  get("api-status").textContent = snapshot.apiEnabled ? "已配置密钥" : "未配置密钥";
  const hint = get("probe-hint");
  hint.hidden = sourceCount > 0;
  hint.textContent = sourceCount ? "" : "请先添加并保存弹幕来源。";
  get("probe-form").hidden = !sourceCount;
  document.dispatchEvent(new CustomEvent("danmaku-diagnostic-snapshot", {detail: {entries}}));
}

async function getJSON(endpoint, options) {
  const response = await fetch(endpoint, {credentials: "same-origin", cache: "no-store", ...options});
  if (response.status === 401 || response.status === 403) throw new Error("请重新登录 NovaEmby 管理员账号后再试。");
  const data = await response.json().catch(() => null);
  if (!response.ok || !data) throw new Error(data?.error || `请求失败（HTTP ${response.status}）。`);
  return data;
}

function csrfToken() {
  const cookie = document.cookie.match(/(?:^|;\s*)nova_csrf=([^;]+)/);
  return cookie ? decodeURIComponent(cookie[1]) : "";
}

async function checkPluginUpdate(manual = false) {
  const button = get("plugin-update-check");
  if (!button || button.getAttribute("aria-disabled") === "true") return;

  const link = get("plugin-update");
  const label = get("plugin-update-label");
  const status = get("plugin-update-status");
  button.setAttribute("aria-disabled", "true");
  if (manual) {
    link.hidden = true;
    status.classList.remove("visually-hidden");
    status.removeAttribute("data-state");
    status.textContent = "正在检查更新…";
  }
  try {
    const options = manual ? {method: "POST", headers: {"X-Nova-CSRF": csrfToken()}} : undefined;
    const {latestVersion, releaseURL} = await getJSON("./update", options);
    if (latestVersion || releaseURL) {
      if (!latestVersion || !releaseURL || new URL(releaseURL).protocol !== "https:") {
        throw new Error("更新信息无效");
      }
      link.href = releaseURL;
      label.textContent = `有更新 v${latestVersion}`;
      link.hidden = false;
      status.classList.add("visually-hidden");
      status.textContent = label.textContent;
    } else {
      link.hidden = true;
      link.removeAttribute("href");
      label.textContent = "";
      if (manual) status.textContent = "暂无更新";
    }
  } catch {
    if (manual) {
      status.dataset.state = "warning";
      status.textContent = "暂时无法检查更新，请稍后重试。";
    }
  } finally {
    button.removeAttribute("aria-disabled");
  }
}

function reload() {
  if (waiting) return waiting;
  waiting = getJSON("./logs").then((snapshot) => {
    renderSnapshot(snapshot);
    error.hidden = true;
  }).catch((failure) => {
    error.textContent = failure.message;
    error.hidden = false;
    document.dispatchEvent(new Event("danmaku-diagnostic-error"));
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
probeLog.addEventListener("click", () => openRequest(probeRequest));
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
    const data = await getJSON("./probe", {
      method: "POST",
      headers: {"Content-Type": "application/json", "X-Nova-CSRF": csrfToken()},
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

async function copyEntries(rows, button, label) {
  const caption = button.querySelector("span") || button;
  const content = rows.map((row) => {
    const details = formattedFields(row.fields);
    return [row.at, `#${row.requestId}`, row.message, details].filter(Boolean).join("  ");
  }).join("\n");
  try {
    if (!navigator.clipboard) throw new Error("clipboard unavailable");
    await navigator.clipboard.writeText(content);
    get("copy-status").textContent = "日志已复制";
    caption.textContent = "已复制";
  } catch {
    const link = document.createElement("a");
    const blob = URL.createObjectURL(new Blob([content], {type: "text/plain;charset=utf-8"}));
    link.href = blob;
    link.download = "NovaEmby-弹幕诊断.txt";
    link.click();
    setTimeout(() => URL.revokeObjectURL(blob), 1000);
    get("copy-status").textContent = "日志已下载";
    caption.textContent = "已下载";
  }
  setTimeout(() => { caption.textContent = label; }, 2000);
}

copy.addEventListener("click", () => copyEntries(entries, copy, "复制日志"));

reload();
get("plugin-update-check")?.addEventListener("click", () => checkPluginUpdate(true));
checkPluginUpdate();
setInterval(() => { if (!document.hidden) reload(); }, 5000);
