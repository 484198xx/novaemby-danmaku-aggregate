(() => {
  "use strict";

  const form = document.getElementById("ai-form");
  if (!form) return;
  const byId = (name) => document.getElementById("ai-" + name);
  const enabled = byId("enabled");
  const url = byId("url");
  const model = byId("model");
  const key = byId("key");
  const clear = byId("clear");
  const fields = byId("fields");
  const save = byId("save");
  const test = byId("test");
  const discard = byId("discard");
  const retry = byId("retry");
  const message = byId("message");
  const help = byId("help-toggle");
  const helpBody = byId("help");
  let saved = null;
  let busy = false;
  let removeKey = false;
  let conflict = false;
  let checking = false;

  help.addEventListener("click", () => {
    helpBody.hidden = !helpBody.hidden;
    help.setAttribute("aria-expanded", String(!helpBody.hidden));
  });
  form.addEventListener("keydown", (event) => {
    if (event.key === "Escape" && !helpBody.hidden) {
      help.click();
      help.focus();
    }
  });

  // Whitelist only these four keys. Never resubmit the rest of the host's
  // settings or use a masked/dummy string as a password.
  function changes() {
    const patch = {};
    if (!saved) return patch;
    if (enabled.checked !== saved.enabled) patch.aiTitleEnabled = enabled.checked;
    if (url.value.trim() !== saved.baseURL) patch.aiBaseURL = url.value.trim();
    if (model.value.trim() !== saved.model) patch.aiModel = model.value.trim();
    if (key.value.trim()) patch.aiApiKey = key.value.trim();
    else if (removeKey) patch.aiApiKey = "";
    return patch;
  }

  function update() {
    const dirty = Object.keys(changes()).length > 0;
    const locked = busy || !saved;
    form.setAttribute("aria-busy", String(busy));
    form.toggleAttribute("data-modified", dirty);
    enabled.disabled = fields.disabled = locked;
    byId("state").textContent = !saved ? (busy ? "读取中" : "未读取")
      : enabled.checked !== saved.enabled ? (enabled.checked ? "待开启" : "待关闭")
        : enabled.checked ? (saved.warning ? "未生效" : "已开启") : "已关闭";
    byId("privacy").hidden = !enabled.checked;
    url.required = model.required = enabled.checked;
    clear.hidden = !saved?.hasKey || !!key.value;
    clear.textContent = removeKey ? "撤销清除" : "清除密钥";
    key.placeholder = removeKey ? "保存后清除" : saved?.hasKey ? "已设置，留空保留" : "无需认证可留空";
    save.disabled = locked || !dirty || conflict;
    test.disabled = locked || dirty || conflict || !saved.enabled || !!saved.warning;
    test.title = test.disabled ? "请先开启并保存有效的 AI 配置" : "用虚构片名请求一次已保存的模型，服务商可能收费";
    discard.hidden = !dirty || conflict;
    retry.hidden = !!saved && !conflict || busy;
    retry.textContent = conflict ? "放弃修改并重新载入" : "重试读取";
    message.parentElement.hidden = !message.textContent && retry.hidden;
    return dirty;
  }

  function feedback(text, state = "") {
    message.textContent = text;
    message.dataset.state = state;
    message.parentElement.hidden = !text && retry.hidden;
  }

  function clearErrors() {
    for (const field of [url, model, key]) {
      field.removeAttribute("aria-invalid");
      field.removeAttribute("aria-errormessage");
    }
  }

  function restore(data) {
    saved = data;
    enabled.checked = data.enabled;
    url.value = data.baseURL;
    model.value = data.model;
    key.value = "";
    removeKey = conflict = false;
    clearErrors();
    feedback(data.warning || "", data.warning ? "warning" : "");
  }

  function invalid(input, text) {
    input.setAttribute("aria-invalid", "true");
    input.setAttribute("aria-errormessage", message.id);
    feedback(text, "warning");
    input.focus();
    message.scrollIntoView({block: "nearest"});
    return false;
  }

  function endpoint(raw) {
    const addr = new URL(raw);
    if (!/^https?:\/\/[^/?#@]+(?:\/|$)/i.test(raw) || /[\s?#\\]/.test(raw) ||
        !addr.hostname || addr.username || addr.password) throw new Error();
    const path = addr.pathname.replace(/\/+$/, "") || "/v1";
    return addr.origin + path + (path.endsWith("/chat/completions") ? "" : "/chat/completions");
  }

  function validate(patch) {
    const addr = url.value.trim();
    if (enabled.checked && !addr) return invalid(url, "开启前请填写 AI 接口地址。");
    if (addr) {
      try {
        endpoint(addr);
        if (new TextEncoder().encode(addr).length > 512) throw new Error();
      } catch {
        return invalid(url, "请填写 HTTP 或 HTTPS 地址，去掉账号、密钥、查询参数和片段。");
      }
    }
    if (enabled.checked && !model.value.trim()) return invalid(model, "请填写模型服务中可用的模型名称。");
    if (/[\x00-\x1f\x7f]/.test(model.value) || new TextEncoder().encode(model.value.trim()).length > 128)
      return invalid(model, "模型名称过长或含有无效字符。");
    if (/[^\x21-\x7e]/.test(key.value.trim()) || key.value.trim().length > 512)
      return invalid(key, "密钥不能包含空格、中文或控制字符。");
    if (saved.hasKey && patch.aiBaseURL !== undefined && patch.aiApiKey === undefined) {
      let same = false;
      try { same = !!addr && endpoint(addr) === endpoint(saved.baseURL); } catch {}
      if (!same) return invalid(key, "接口地址已更换，请填写新密钥或点「清除密钥」，避免将旧密钥发送给新服务。");
    }
    return true;
  }

  async function request(path, options = {}) {
    const target = new URL(path, location.href);
    if (target.origin !== location.origin) throw new Error("请从 NovaEmby 管理页打开插件。");
    const controller = new AbortController();
    const timer = setTimeout(() => controller.abort(), 12000);
    try {
      const response = await fetch(target, {
        credentials: "same-origin", cache: "no-store", redirect: "error", signal: controller.signal, ...options,
      });
      if (response.status === 401 || response.status === 403) throw new Error("登录已失效，请重新登录 NovaEmby 管理员账号。");
      if (!response.ok) {
        if (path === "./ai-test") {
          if (response.status === 409) throw new Error("AI 配置已变更，请刷新页面核对后再测试。");
          throw new Error("无法执行 AI 测试（HTTP " + response.status + "）。");
        }
        const error = new Error("AI 配置" + (options.method ? "保存" : "读取") + "失败（HTTP " + response.status + "）。");
        error.status = response.status;
        throw error;
      }
      // Never surface or log a native error body, which can echo form data.
      return options.method === "PUT" ? null : await response.json();
    } catch (error) {
      if (controller.signal.aborted) throw new Error("连接超时，请检查 NovaEmby 后重试。");
      if (error instanceof TypeError || error instanceof SyntaxError) throw new Error("无法读取 NovaEmby 的响应，请稍后重试。");
      throw error;
    } finally { clearTimeout(timer); }
  }

  async function read() {
    const data = await request("./ai-settings");
    if (typeof data?.enabled !== "boolean" || typeof data.hasKey !== "boolean" ||
        typeof data.baseURL !== "string" || typeof data.model !== "string" || !Number.isSafeInteger(data.revision)) {
      throw new Error("无法识别 AI 配置，请重试读取。");
    }
    return data;
  }

  // A proxy may mount NovaEmby below a prefix. Check that route before
  // sending a credential. Do not retry a write against a second URL.
  async function write(patch) {
    const native = "/api/v1/admin/plugins/danmaku-aggregate/config";
    const mount = location.pathname.match(/^(.*)\/danmaku-aggregate\/?$/)?.[1] || "";
    const prefix = mount.replace(/\/(?:emby|mediabrowser)$/i, "");
    let path = native;
    if (prefix) {
      try {
        const value = await request(prefix + native);
        if (value?.values && typeof value.values === "object" && !Array.isArray(value.values)) path = prefix + native;
      } catch (error) {
        if (![404, 405].includes(error.status)) throw error;
      }
    }
    let csrf;
    try { csrf = csrfToken(); } catch {}
    if (!csrf) throw new Error("登录校验已失效，请重新登录 NovaEmby 管理员账号后保存。");
    await request(path, {
      method: "PUT", headers: {"Content-Type": "application/json", "X-Nova-CSRF": csrf},
      body: JSON.stringify(patch),
    });
  }

  function same(a, b) {
    return a.enabled === b.enabled && a.baseURL === b.baseURL && a.model === b.model &&
      a.hasKey === b.hasKey && a.revision === b.revision;
  }

  // Use the existing diagnostics refresh to notice edits in the host's
  // settings drawer. Never replace a local draft while the user is typing.
  document.addEventListener("danmaku-diagnostic-snapshot", async (event) => {
    const revision = event.detail?.aiRevision;
    if (!Number.isSafeInteger(revision) || !saved || saved.revision === revision ||
        busy || checking || conflict || Object.keys(changes()).length) return;
    const before = saved;
    checking = true;
    try {
      const latest = await read();
      if (!busy && before === saved && !conflict && !Object.keys(changes()).length && !same(saved, latest)) {
        restore(latest);
        update();
      }
    } catch {
      // Preserve the last confirmed state. An explicit save checks again.
    } finally { checking = false; }
  });

  async function load() {
    if (busy) return;
    busy = true;
    feedback("正在读取 AI 配置…");
    update();
    try { restore(await read()); }
    catch (error) { feedback(error.message, "warning"); }
    finally { busy = false; update(); }
  }

  function edit() {
    clearErrors();
    const dirty = update();
    if (conflict) return;
    if (!dirty) feedback(saved?.warning || "", saved?.warning ? "warning" : "");
    else if (removeKey) feedback("保存后将清除 AI 密钥。", "warning");
    else feedback("有未保存的 AI 配置。");
  }

  form.addEventListener("input", (event) => {
    if (event.target === key && key.value) removeKey = false;
    edit();
  });
  clear.addEventListener("click", () => { removeKey = !removeKey; edit(); });
  discard.addEventListener("click", () => { restore(saved); update(); enabled.focus({preventScroll: true}); });
  retry.addEventListener("click", load);
  test.addEventListener("click", async () => {
    if (test.disabled || busy || !saved || Object.keys(changes()).length) return;
    let csrf;
    try { csrf = csrfToken(); } catch {}
    if (!csrf) return feedback("登录校验已失效，请重新登录 NovaEmby 管理员账号后测试。", "warning");
    busy = true;
    update();
    test.textContent = "测试中";
    feedback("正在用虚构片名测试已保存的 AI 接口…");
    try {
      const data = await request("./ai-test", {
        method: "POST", headers: {"Content-Type": "application/json", "X-Nova-CSRF": csrf},
        body: JSON.stringify({revision: saved.revision}),
      });
      if (typeof data?.requested !== "boolean" || typeof data.ok !== "boolean" ||
          typeof data.message !== "string" || !Number.isSafeInteger(data.elapsedMs)) {
        throw new Error("无法读取 AI 测试结果，请刷新页面后重试。");
      }
      const action = data.httpStatus === 0 ? "已尝试请求，模型未响应" : data.httpStatus === 200 ? "已请求 1 次 · 模型 HTTP 200" : "已请求 1 次";
      const elapsed = data.elapsedMs === 0 ? "不足 1 毫秒" : data.elapsedMs + " 毫秒";
      const status = data.requested ? action + " · " + elapsed : "未调用 AI";
      feedback(status + " · " + data.message + (data.ok ? "。播放时请在「请求日志」中选择用户和影片查看补查结果。" : ""), data.ok ? "success" : "warning");
    } catch (error) {
      feedback(error.message, "warning");
    } finally {
      busy = false;
      test.textContent = "测试 AI";
      update();
      if (document.activeElement === document.body) test.focus({preventScroll: true});
      document.dispatchEvent(new Event("danmaku-refresh-diagnostics"));
    }
  });
  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (save.disabled || busy || conflict) return;
    const patch = changes();
    if (!Object.keys(patch).length || !validate(patch)) return;
    const expected = {enabled: enabled.checked, baseURL: url.value.trim(), model: model.value.trim(),
      hasKey: patch.aiApiKey === undefined ? saved.hasKey : !!patch.aiApiKey};
    busy = true;
    update();
    save.textContent = "保存中…";
    feedback("");
    let written = false;
    try {
      if (!same(await read(), saved)) {
        conflict = true;
        throw new Error("其他页面已修改 AI 配置。本页输入已保留，请核对后重新载入。");
      }
      await write(patch);
      written = true;
      const data = await read();
      if (data.enabled !== expected.enabled || data.baseURL !== expected.baseURL ||
          data.model !== expected.model || data.hasKey !== expected.hasKey || data.warning) {
        conflict = true;
        throw new Error(removeKey && data.hasKey
          ? "原密钥仍在，请在 NovaEmby「插件设置」中清除后重新载入。"
          : "读回的配置与填写内容不一致，请核对「插件设置」后重新载入。");
      }
      restore(data);
      feedback(data.enabled ? "已保存，AI 别名补查已开启。" : "已保存，AI 别名补查已关闭。", "success");
      document.dispatchEvent(new Event("ai-settings-saved"));
    } catch (error) {
      if (written && !conflict) {
        conflict = true;
        feedback("已提交，暂时无法确认是否生效。请重新载入核对。", "warning");
      } else feedback(error.message, "warning");
    } finally {
      busy = false;
      save.textContent = "保存 AI 配置";
      update();
      if (document.activeElement === document.body) {
        (conflict ? retry : save.disabled ? enabled : save).focus({preventScroll: true});
      }
      message.scrollIntoView({block: "nearest"});
    }
  });

  load();
})();
