(() => {
  const root = document.getElementById("source-manager");
  if (!root) return;

  const maxSources = 8;
  const defaultConcurrency = 4;
  const maxConcurrency = 8;
  const configEndpoint = "./source-settings";
  const nativeConfigEndpoint = "/api/v1/admin/plugins/danmaku-aggregate/config";
  const modeNotes = {
    merge: "汇总各来源的弹幕，自动去重。",
    fallback: "从上到下依次查询，找到弹幕就停止。",
    progressive: "首批弹幕返回后最多再等 1 秒。开启缓存时，晚到的弹幕会补入缓存。",
  };
  root.classList.add("source-manager");
  root.innerHTML = `
    <div class="source-heading">
      <h2 id="source-manager-title"><svg class="icon" aria-hidden="true"><use href="#i-layers"/></svg>弹幕来源</h2>
      <span class="source-count"></span>
      <button class="source-add" type="button" disabled aria-describedby="source-address-note"><svg class="icon" aria-hidden="true"><use href="#i-plus"/></svg>添加来源</button>
    </div>
    <form class="source-form" novalidate>
      <fieldset class="source-fields" disabled>
        <legend class="visually-hidden">弹幕源与聚合策略</legend>
        <p id="source-address-note" hidden>填写弹弹play 兼容地址，点开可查看完整路径。</p>
        <div class="source-table" hidden>
          <div class="source-columns" aria-hidden="true">
            <span>顺序</span>
            <span>来源名称</span>
            <span>API 地址</span>
            <span class="source-limit-column" title="此来源可同时处理的请求数（1–8）">并发上限</span>
            <span>操作</span>
          </div>
          <ol class="source-list" id="source-list" role="list" aria-label="弹幕源顺序"></ol>
          <button class="source-expand" type="button" aria-expanded="false" aria-controls="source-list" hidden></button>
        </div>
        <div class="source-empty" hidden>
          <svg class="icon" aria-hidden="true"><use href="#i-layers"/></svg>
          <strong>还没有弹幕来源</strong>
          <p>可使用自建或公益服务提供的弹弹play 兼容地址。</p>
        </div>
        <div class="source-preferences">
          <span id="source-mode-label">聚合策略</span>
          <div class="source-mode" role="radiogroup" aria-labelledby="source-mode-label" aria-describedby="source-mode-note">
            <label><input type="radio" name="mode" value="merge" checked><span>合并去重</span></label>
            <label><input type="radio" name="mode" value="progressive"><span>快速聚合</span></label>
            <label><input type="radio" name="mode" value="fallback"><span>优先级回退</span></label>
          </div>
          <p id="source-mode-note" aria-live="polite"></p>
        </div>
      </fieldset>
      <div class="source-footer" hidden>
        <div class="source-feedback" role="status" aria-atomic="true">
          <svg class="icon feedback-warning" aria-hidden="true"><use href="#i-warning"/></svg>
          <svg class="icon feedback-success" aria-hidden="true"><use href="#i-check"/></svg>
          <div><p class="feedback-title"></p><p class="feedback-detail"></p><p class="feedback-id"></p></div>
        </div>
        <div class="source-actions">
          <button class="source-reload" type="button" hidden>重试读取</button>
          <button class="source-discard" type="button" hidden disabled>放弃修改</button>
          <button class="source-save primary" type="submit" hidden disabled>保存来源</button>
        </div>
      </div>
    </form>
    <template class="source-row-template">
      <li class="source-row">
        <span class="source-position" aria-hidden="true"></span>
        <label class="source-name">
          <span class="source-field-label">名称 <small>选填</small></span>
          <input type="text" placeholder="名称（选填）" autocomplete="off">
        </label>
        <label class="source-url">
          <span class="source-field-label">API 基础地址</span>
          <input type="text" inputmode="url" placeholder="https://域名/访问码" aria-describedby="source-address-note" autocomplete="off" spellcheck="false" required>
        </label>
        <div class="source-concurrency" title="此来源可同时处理的请求数（1–8）">
          <span class="source-field-label">并发</span>
          <div class="limit-adjust">
            <button type="button" data-action="less" title="降低并发"><svg class="icon" aria-hidden="true"><use href="#i-minus"/></svg></button>
            <input type="number" min="1" max="${maxConcurrency}" step="1" inputmode="numeric" required>
            <button type="button" data-action="more" title="增加并发"><svg class="icon" aria-hidden="true"><use href="#i-plus"/></svg></button>
          </div>
        </div>
        <div class="source-row-actions">
          <button class="source-edit" type="button" data-action="edit" title="编辑名称和地址"><svg class="icon" aria-hidden="true"><use href="#i-edit"/></svg></button>
          <button class="source-move" type="button" data-action="up" title="上移"><svg class="icon" aria-hidden="true"><use href="#i-up"/></svg></button>
          <button class="source-move" type="button" data-action="down" title="下移"><svg class="icon down" aria-hidden="true"><use href="#i-up"/></svg></button>
          <button class="source-remove" type="button" data-action="remove" title="移除"><svg class="icon" aria-hidden="true"><use href="#i-remove"/></svg></button>
        </div>
        <p class="source-field-error" role="alert" hidden></p>
      </li>
    </template>`;

  const find = (selector) => root.querySelector(selector);
  const form = find(".source-form");
  const fields = find(".source-fields");
  const table = find(".source-table");
  const list = find(".source-list");
  const compact = window.matchMedia("(max-width: 690px)");
  const expand = find(".source-expand");
  const mode = form.elements.namedItem("mode");
  const add = find(".source-add");
  const save = find(".source-save");
  const discard = find(".source-discard");
  const reload = find(".source-reload");
  const footer = find(".source-footer");
  const feedback = find(".source-feedback");
  const addressNote = find("#source-address-note");
  const template = find(".source-row-template");

  let saved;
  let draft = [];
  let pending = false;
  let conflict = false;
  let expanded = false;

  function updateVisibility() {
    const limit = compact.matches ? 2 : 3;
    expand.hidden = draft.length <= limit;
    expand.setAttribute("aria-expanded", String(expanded));
    if (!expand.hidden) expand.textContent = expanded ? "收起来源" : `展开其余 ${draft.length - limit} 个来源`;
    Array.from(list.children).forEach((row, index) => {
      row.hidden = !expanded && index >= limit;
    });
  }

  expand.addEventListener("click", (event) => {
    const firstHidden = list.querySelector("[hidden].source-row");
    expanded = !expanded;
    updateVisibility();
    if (firstHidden && !event.detail) firstHidden.querySelector("input").focus();
    (firstHidden || expand).scrollIntoView({block: "nearest"});
  });
  compact.addEventListener("change", () => {
    if (list.contains(document.activeElement)) expanded = true;
    list.querySelectorAll(".source-url input").forEach((input, index) => {
      if (document.activeElement !== input) previewAddress(input, draft[index].url);
    });
    updateVisibility();
  });

  function updateFooter() {
    footer.hidden = save.hidden && discard.hidden && reload.hidden && feedback.hidden;
  }

  function updateControls() {
    const ready = Boolean(saved) && !pending;
    const changed = Boolean(saved) && (mode.value !== saved.mode || JSON.stringify(draft) !== JSON.stringify(saved.sources));
    fields.disabled = !ready;
    add.disabled = !ready || draft.length >= maxSources;
    save.disabled = !ready || !changed || conflict;
    discard.disabled = !ready || !changed;
    save.hidden = discard.hidden = !changed || conflict;
    reload.disabled = pending;
    root.toggleAttribute("data-modified", changed);
    find(".source-count").textContent = saved ? `${draft.length} / ${maxSources}` : "";
    addressNote.hidden = !saved || draft.length <= saved.sources.length;
    add.title = draft.length >= maxSources ? `最多添加 ${maxSources} 个来源` : "";
    find(".source-preferences").hidden = draft.length < 2;
    const note = find("#source-mode-note");
    if (note.textContent !== modeNotes[mode.value]) note.textContent = modeNotes[mode.value];
    updateFooter();
    return changed;
  }

  function showFeedback(message, state = "", detail = "", requestId = "") {
    feedback.hidden = !message;
    feedback.dataset.state = state;
    find(".feedback-title").textContent = message;
    find(".feedback-detail").textContent = detail;
    find(".feedback-id").textContent = requestId ? `请求编号 ${requestId}` : "";
    updateFooter();
  }

  function showError(error) {
    showFeedback(error.message, "warning", error.detail, error.requestId);
  }

  function clearValidation() {
    const invalid = list.querySelector('[aria-invalid="true"]');
    if (!invalid) return;
    invalid.removeAttribute("aria-invalid");
    invalid.removeAttribute("aria-errormessage");
    invalid.closest(".source-row").querySelector(".source-field-error").hidden = true;
  }

  function invalidField(input, text) {
    const row = input.closest(".source-row");
    if (row.hidden) {
      expanded = true;
      updateVisibility();
    }
    const note = row.querySelector(".source-field-error");
    note.id = `source-field-error-${row.dataset.index}`;
    note.textContent = text;
    note.hidden = false;
    input.setAttribute("aria-invalid", "true");
    input.setAttribute("aria-errormessage", note.id);
    input.focus({preventScroll: true});
    row.scrollIntoView({block: "nearest"});
  }

  function edited() {
    const changed = updateControls();
    if (!conflict) showFeedback(changed ? "有未保存的修改" : "");
  }

  function updateLimit(row) {
    const input = row.querySelector(".source-concurrency input");
    row.querySelector('[data-action="less"]').disabled = input.valueAsNumber <= 1;
    row.querySelector('[data-action="more"]').disabled = input.valueAsNumber >= maxConcurrency;
  }

  // Keep private paths in the draft, not underneath transparent text.
  // Only reveal them while the corresponding field is being edited.
  function previewAddress(input, value) {
    input.title = "";
    if (!value.trim()) {
      input.value = "";
      return;
    }
    try {
      const url = new URL(value);
      if (!/^https?:$/.test(url.protocol)) throw new Error();
      const masked = url.pathname !== "/" || url.search || url.username || url.password || url.hash;
      input.value = compact.matches ? url.host + (masked ? "/••" : "") : url.origin + (masked ? "/••••" : "");
      input.title = "点击查看和编辑完整地址";
    } catch {
      input.value = "地址无效，点击修改";
    }
  }
  function renderRows() {
    const rows = document.createDocumentFragment();
    draft.forEach((entry, index) => {
      const row = template.content.firstElementChild.cloneNode(true);
      const number = index + 1;
      row.dataset.index = String(index);
      row.querySelector(".source-position").textContent = String(number).padStart(2, "0");
      row.querySelector(".source-concurrency").hidden = saved.config.native;
      for (const [field, label] of [["name", "名称"], ["url", "API 基础地址"], ["concurrency", "并发上限"]]) {
        const input = row.querySelector(`.source-${field} input`);
        input.value = entry[field];
        input.setAttribute("aria-label", `来源 ${number} ${label}`);
        if (field === "url") {
          previewAddress(input, entry.url);
          input.addEventListener("focus", () => { input.value = entry.url; });
          input.addEventListener("blur", () => previewAddress(input, entry.url));
        }
        input.addEventListener("input", () => {
          entry[field] = input.value;
          if (field === "concurrency") updateLimit(row);
          clearValidation();
          edited();
        });
      }
      row.querySelector('[data-action="edit"]').setAttribute("aria-label", `编辑来源 ${number}`);
      row.querySelector('[data-action="less"]').setAttribute("aria-label", `降低来源 ${number} 并发上限`);
      row.querySelector('[data-action="more"]').setAttribute("aria-label", `增加来源 ${number} 并发上限`);
      updateLimit(row);
      const up = row.querySelector('[data-action="up"]');
      const down = row.querySelector('[data-action="down"]');
      up.disabled = index === 0;
      down.disabled = index === draft.length - 1;
      if (draft.length === 1) {
        up.remove();
        down.remove();
      }
      up.setAttribute("aria-label", `上移来源 ${number}`);
      down.setAttribute("aria-label", `下移来源 ${number}`);
      row.querySelector('[data-action="remove"]').setAttribute("aria-label", `移除来源 ${number}`);
      rows.append(row);
    });
    list.replaceChildren(rows);
    updateVisibility();
    table.hidden = draft.length === 0;
    find(".source-empty").hidden = !saved || draft.length > 0;
    updateControls();
  }

  function useSettings(config) {
    const sources = config.sources.split("\n").map((line) => line.trim()).filter(Boolean).map((line, index) => {
      const separator = line.indexOf("|");
      const entry = separator < 0
        ? {name: "", url: line}
        : {name: line.slice(0, separator).trim(), url: line.slice(separator + 1).trim()};
      return {...entry, concurrency: String(config.concurrency?.[index] ?? defaultConcurrency)};
    });
    saved = {config, sources, mode: config.mode};
    root.toggleAttribute("data-native", config.native);
    draft = saved.sources.map((entry) => ({...entry}));
    mode.value = saved.mode;
    conflict = false;
    reload.hidden = true;
    renderRows();
  }

  async function requestSettings(options, native = false) {
    const endpoint = native ? nativeConfigEndpoint : configEndpoint;
    const response = await fetch(endpoint, {credentials: "same-origin", cache: "no-store", ...options})
      .catch(() => { throw new Error("连接 NovaEmby 失败，请重试。"); });
    if (response.status === 401 || response.status === 403) {
      throw new Error("请重新登录 NovaEmby 管理员账号后再试。");
    }
    if (response.status === 409) {
      conflict = true;
      throw new Error("服务器配置已被更新。当前修改已保留，可以重新载入后再编辑。");
    }
    const data = await response.json().catch(() => null);
    if (!response.ok) {
      const message = data?.message || data?.error;
      const sourceError = typeof message === "string" && message.match(/第 \d+ 行(?:需要填写有效的 HTTP 或 HTTPS 弹幕接口地址|的弹幕接口地址包含无法解析的查询参数)|最多配置 \d+ 个不同的弹幕源/);
      const concurrencyError = typeof message === "string" &&
        message.match(/每个不同的弹幕源须对应一个并发上限|来源 \d+ 的并发上限须为 1 到 \d+ 的整数/);
      if (sourceError || concurrencyError) throw new Error((sourceError || concurrencyError)[0]);
      const writing = options?.method === "PUT";
      const error = new Error(`${writing ? "保存" : "读取"}弹幕来源失败（HTTP ${response.status}）`);
      if (writing && response.status === 500 && message === "无法保存弹幕源设置") {
        error.detail = "插件未能写入配置。请检查数据目录的写入权限和剩余空间，再重试。";
      } else if (writing) {
        error.detail = "已保留填写的内容，请稍后重试。";
      } else {
        error.detail = saved ? "未能核对服务器配置，修改已保留。请稍后再保存。" : "请重试读取，或检查插件是否正常运行。";
      }
      const id = response.headers.get("X-Request-Id");
      if (/^[a-f0-9-]{8,64}$/i.test(id || "")) error.requestId = id;
      throw error;
    }
    if (!data?.values) {
      throw new Error("服务器返回的弹幕源配置格式无效。");
    }
    return {
      sources: typeof data.values.sources === "string" ? data.values.sources : "",
      mode: Object.hasOwn(modeNotes, data.values.mode) ? data.values.mode : "merge",
      concurrency: Array.isArray(data.values.concurrency) ? data.values.concurrency : undefined,
      native: native || data.native === true,
    };
  }

  async function loadSettings() {
    pending = true;
    updateControls();
    showFeedback("正在读取弹幕源配置…");
    try {
      const config = await requestSettings();
      useSettings(config);
      showFeedback(config.native ? "旧配置已备份，可以升级到 0.1.6。" : "", config.native ? "success" : "");
    } catch (error) {
      showError(error);
      reload.textContent = conflict ? "放弃修改并重新载入" : "重试读取";
      reload.hidden = false;
    } finally {
      pending = false;
      updateControls();
    }
  }

  reload.addEventListener("click", loadSettings);
  find(".source-mode").addEventListener("change", edited);
  add.addEventListener("click", () => {
    if (add.disabled) return;
    expanded = true;
    draft.push({name: "", url: "", concurrency: String(defaultConcurrency)});
    renderRows();
    edited();
    list.lastElementChild.querySelector(".source-url input").focus();
  });
  list.addEventListener("click", (event) => {
    const button = event.target.closest("button[data-action]");
    if (!button) return;
    const index = Number(button.closest(".source-row").dataset.index);
    const action = button.dataset.action;
    if (action === "edit") {
      const field = list.children[index].querySelector(".source-name input");
      field.focus();
      field.select();
      return;
    }
    if (action === "more" || action === "less") {
      const input = list.children[index].querySelector(".source-concurrency input");
      if (action === "more") input.stepUp();
      else input.stepDown();
      input.dispatchEvent(new Event("input", {bubbles: true}));
      if (button.disabled) input.focus({preventScroll: true});
      return;
    }
    if (action === "remove") {
      draft.splice(index, 1);
      renderRows();
      const near = list.children[Math.min(index, draft.length - 1)];
      (near?.querySelector('[data-action="remove"]') || add).focus();
    } else {
      const other = index + (action === "up" ? -1 : 1);
      if (list.children[other].hidden) expanded = true;
      [draft[index], draft[other]] = [draft[other], draft[index]];
      renderRows();
      const row = list.children[other];
      (row.querySelector(`[data-action="${action}"]:not(:disabled)`) || row.querySelector(".source-name input")).focus();
    }
    edited();
  });
  discard.addEventListener("click", () => {
    useSettings(saved.config);
    showFeedback("已放弃未保存的修改。");
    (add.disabled ? find(".source-mode input:checked") : add).focus({preventScroll: true});
  });
  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (save.disabled) return;
    clearValidation();
    const lines = [];
    const concurrency = [];
    const addresses = new Map();
    for (const [index, entry] of draft.entries()) {
      const row = list.children[index];
      const nameInput = row.querySelector(".source-name input");
      const name = entry.name.trim();
      if (name.includes("|")) return invalidField(nameInput, "名称中不能包含竖线（|）。");
      const input = row.querySelector(".source-url input");
      const url = entry.url.trim().replaceAll("|", "%7C");
      let normalized = "";
      try {
        const address = new URL(url);
        const authority = url.match(/^https?:\/\/([^/?#]+)/i)?.[1];
        if (authority && !authority.includes("@") && address.hostname && !address.hash) {
          normalized = address.origin + address.pathname.replace(/\/+$/, "") + address.search;
        }
      } catch {}
      const duplicate = addresses.get(normalized);
      const issue = !normalized ? "请输入有效的 HTTP 或 HTTPS API 基础地址。"
        : duplicate ? `与来源 ${duplicate} 的 API 基础地址重复。` : "";
      if (issue || !input.validity.valid) return invalidField(input, issue || "请检查 API 基础地址。");
      addresses.set(normalized, index + 1);
      lines.push(name ? `${name} | ${url}` : url);
      if (!saved.config.native) {
        const limitInput = row.querySelector(".source-concurrency input");
        if (!limitInput.validity.valid) return invalidField(limitInput, `并发上限须为 1–${maxConcurrency} 的整数。`);
        concurrency.push(limitInput.valueAsNumber);
      }
    }

    const csrf = document.cookie.match(/(?:^|;\s*)nova_csrf=([^;]+)/);
    pending = true;
    updateControls();
    save.textContent = "正在保存…";
    showFeedback("");
    try {
      const latest = await requestSettings();
      if (latest.sources !== saved.config.sources || latest.mode !== saved.config.mode || latest.native !== saved.config.native ||
          JSON.stringify(latest.concurrency) !== JSON.stringify(saved.config.concurrency)) {
        conflict = true;
        throw new Error("服务器配置已被更新。当前修改已保留，可以重新载入后再编辑。");
      }
      const {sources, mode: previousMode, concurrency: previousConcurrency, native} = saved.config;
      const patch = {sources: lines.join("\n"), mode: mode.value};
      if (!native) {
        patch.concurrency = concurrency;
        patch.previous = {sources, mode: previousMode, concurrency: previousConcurrency};
      }
      const data = await requestSettings({
        method: "PUT",
        headers: {"Content-Type": "application/json", "X-Nova-CSRF": csrf ? decodeURIComponent(csrf[1]) : ""},
        body: JSON.stringify(patch),
      }, native);
      useSettings(data);
      showFeedback("已保存，下次请求将使用新配置。", "success");
      footer.scrollIntoView({block: "nearest"});
      document.dispatchEvent(new Event("source-settings-saved"));
    } catch (error) {
      showError(error);
      if (conflict) {
        reload.textContent = "放弃修改并重新载入";
        reload.hidden = false;
      }
      footer.scrollIntoView({block: "nearest"});
    } finally {
      pending = false;
      save.textContent = "保存来源";
      updateControls();
      if (save.hidden && (document.activeElement === form || document.activeElement === document.body)) {
        (conflict ? reload : add.disabled ? find(".source-mode input:checked") : add).focus({preventScroll: true});
      }
    }
  });

  loadSettings();
})();
