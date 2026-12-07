(() => {
  const root = document.getElementById("source-manager");
  if (!root) return;

  const maxSources = 8;
  const defaultConcurrency = 4;
  const maxConcurrency = 8;
  const configEndpoint = "./source-settings";
  const nativeConfigEndpoint = "/api/v1/admin/plugins/danmaku-aggregate/config";
  const modeNotes = {
    merge: "汇总所有成功匹配的来源，并去掉重复弹幕。",
    fallback: "按列表顺序寻找第一个有弹幕的来源。",
    progressive: "并发查询各来源。收到首批弹幕后最多再等 1 秒，合并去重后返回。晚到的弹幕合并进缓存，供下次请求使用。",
  };
  root.classList.add("source-manager");
  root.innerHTML = `
    <div class="source-heading">
      <div class="source-title">
        <h2 id="source-manager-title">弹幕来源</h2>
        <p id="source-address-note">支持弹弹play 兼容地址，例如 <code>https://你的服务域名/访问码</code>。</p>
      </div>
      <div class="source-tools">
        <span class="source-count"></span>
        <button class="source-add" type="button" aria-describedby="source-address-note">＋ 添加来源</button>
      </div>
    </div>
    <form class="source-form" novalidate>
      <fieldset class="source-fields" disabled>
        <legend class="visually-hidden">弹幕源与聚合策略</legend>
        <div class="source-table" hidden>
          <div class="source-columns" aria-hidden="true">
            <span>顺序</span>
            <span>名称 <small>选填</small></span>
            <span>API 基础地址</span>
            <span class="source-limit-column" title="此来源可同时处理的请求数（1–8）">并发上限</span>
            <span>操作</span>
          </div>
          <ol class="source-list" role="list" aria-label="弹幕源顺序"></ol>
        </div>
        <p class="source-empty" hidden>尚未配置弹幕来源。</p>
        <div class="source-preferences">
          <label class="source-mode">聚合策略
            <select aria-describedby="source-mode-note">
              <option value="merge">合并去重</option>
              <option value="fallback">按优先级回退</option>
              <option value="progressive">快速聚合</option>
            </select>
          </label>
          <p id="source-mode-note"></p>
        </div>
      </fieldset>
      <div class="source-footer" hidden>
        <p class="source-feedback" role="status" aria-live="polite"></p>
        <div class="source-actions">
          <button class="source-reload" type="button" hidden>重试读取</button>
          <button class="source-discard" type="button" hidden disabled>放弃修改</button>
          <button class="source-save primary" type="submit" hidden disabled>保存配置</button>
        </div>
      </div>
    </form>
    <template class="source-row-template">
      <li class="source-row">
        <span class="source-position" aria-hidden="true"></span>
        <label class="source-name">
          <span class="source-field-label">名称 <small>选填</small></span>
          <input type="text" placeholder="例如 自建弹幕" autocomplete="off">
        </label>
        <label class="source-url">
          <span class="source-field-label">API 基础地址</span>
          <input type="url" aria-describedby="source-address-note" autocomplete="off" spellcheck="false" required>
        </label>
        <label class="source-concurrency" title="此来源可同时处理的请求数（1–8）">
          <span class="source-field-label">并发上限</span>
          <input type="number" min="1" max="${maxConcurrency}" step="1" inputmode="numeric" required>
        </label>
        <div class="source-row-actions">
          <button class="source-move" type="button" data-action="up" title="上移">↑</button>
          <button class="source-move" type="button" data-action="down" title="下移">↓</button>
          <button class="source-remove" type="button" data-action="remove">移除</button>
        </div>
      </li>
    </template>`;

  const find = (selector) => root.querySelector(selector);
  const form = find(".source-form");
  const fields = find(".source-fields");
  const table = find(".source-table");
  const list = find(".source-list");
  const mode = find(".source-mode select");
  const add = find(".source-add");
  const save = find(".source-save");
  const discard = find(".source-discard");
  const reload = find(".source-reload");
  const footer = find(".source-footer");
  const feedback = find(".source-feedback");
  const template = find(".source-row-template");

  let saved;
  let draft = [];
  let pending = false;
  let conflict = false;

  function updateFooter() {
    footer.hidden = save.hidden && discard.hidden && reload.hidden && !feedback.textContent;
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
    find(".source-count").textContent = saved ? `${draft.length} / ${maxSources} 个来源` : "";
    find(".source-preferences").hidden = draft.length < 2;
    find("#source-mode-note").textContent = modeNotes[mode.value];
    updateFooter();
    return changed;
  }

  function showFeedback(message, state = "") {
    feedback.textContent = message;
    feedback.dataset.state = state;
    updateFooter();
  }

  function edited() {
    const changed = updateControls();
    if (!conflict) showFeedback(changed ? "有未保存的修改" : "");
  }

  function renderRows() {
    const rows = document.createDocumentFragment();
    draft.forEach((entry, index) => {
      const row = template.content.firstElementChild.cloneNode(true);
      const number = index + 1;
      row.dataset.index = String(index);
      row.querySelector(".source-position").textContent = String(number);
      row.querySelector(".source-concurrency").hidden = saved.config.native;
      for (const [field, label] of [["name", "名称"], ["url", "API 基础地址"], ["concurrency", "并发上限"]]) {
        const input = row.querySelector(`.source-${field} input`);
        input.value = entry[field];
        input.setAttribute("aria-label", `来源 ${number} ${label}`);
        input.addEventListener("input", () => {
          entry[field] = input.value;
          input.setCustomValidity("");
          edited();
        });
      }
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
      throw new Error(sourceError?.[0] || concurrencyError?.[0] || `无法读取或保存弹幕源配置（HTTP ${response.status}）。`);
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
      showFeedback(error.message, "warning");
      reload.textContent = conflict ? "放弃修改并重新载入" : "重试读取";
      reload.hidden = false;
    } finally {
      pending = false;
      updateControls();
    }
  }

  reload.addEventListener("click", loadSettings);
  mode.addEventListener("change", edited);
  add.addEventListener("click", () => {
    if (add.disabled) return;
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
    if (action === "remove") {
      draft.splice(index, 1);
      renderRows();
      const near = list.children[Math.min(index, draft.length - 1)];
      (near?.querySelector('[data-action="remove"]') || add).focus();
    } else {
      const other = index + (action === "up" ? -1 : 1);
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
    (add.disabled ? mode : add).focus();
  });
  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (save.disabled) return;
    const lines = [];
    const concurrency = [];
    const addresses = new Map();
    for (const [index, entry] of draft.entries()) {
      const row = list.children[index];
      const nameInput = row.querySelector(".source-name input");
      const name = entry.name.trim();
      nameInput.setCustomValidity(name.includes("|") ? "名称中不能包含竖线（|）。" : "");
      if (!nameInput.reportValidity()) {
        nameInput.focus();
        showFeedback(`请检查来源 ${index + 1} 的名称。`, "warning");
        return;
      }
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
      input.setCustomValidity(issue);
      if (!input.reportValidity()) {
        input.focus();
        showFeedback(duplicate ? `来源 ${index + 1} ${issue}` : `请检查来源 ${index + 1} 的 API 基础地址。`, "warning");
        return;
      }
      addresses.set(normalized, index + 1);
      lines.push(name ? `${name} | ${url}` : url);
      if (!saved.config.native) {
        const limitInput = row.querySelector(".source-concurrency input");
        if (!limitInput.reportValidity()) {
          limitInput.focus();
          showFeedback(`来源 ${index + 1} 的并发上限须为 1–${maxConcurrency} 的整数。`, "warning");
          return;
        }
        concurrency.push(limitInput.valueAsNumber);
      }
    }

    const csrf = document.cookie.match(/(?:^|;\s*)nova_csrf=([^;]+)/);
    pending = true;
    updateControls();
    save.textContent = "正在保存…";
    showFeedback("正在保存弹幕来源…");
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
      showFeedback("已保存，播放器后续请求将使用新配置。", "success");
      document.dispatchEvent(new Event("source-settings-saved"));
    } catch (error) {
      showFeedback(error.message, "warning");
      if (conflict) {
        reload.textContent = "放弃修改并重新载入";
        reload.hidden = false;
      }
    } finally {
      pending = false;
      save.textContent = "保存配置";
      updateControls();
      if (save.hidden && (document.activeElement === form || document.activeElement === document.body)) {
        (conflict ? reload : add.disabled ? mode : add).focus();
      }
    }
  });

  loadSettings();
})();
