const DEFAULT_WS_PORT = 17325;

function popupLanguage() {
  let language;
  try {
    language = chrome.i18n?.getUILanguage?.()?.trim();
  } catch (_) {}
  language ||= globalThis.navigator?.language || globalThis.navigator?.languages?.[0] || "en";
  return /^zh(?:[-_]|$)/i.test(language) ? "zh-CN" : "en";
}

const language = popupLanguage();
const t = (en, zh) => language === "zh-CN" ? zh : en;
const zhLabels = {
  status: "\u8fde\u63a5\u72b6\u6001",
  checking: "\u6b63\u5728\u68c0\u67e5...",
  profile: "\u914d\u7f6e",
  defaultProfile: "\u9ed8\u8ba4",
  port: "\u672c\u5730\u7aef\u53e3",
  windows: "\u5de5\u4f5c\u7a97\u53e3",
  none: "\u65e0",
  slots: "\u6d3b\u8dc3\u69fd\u4f4d",
  contracts: "DOM \u5951\u7ea6",
  pending: "\u5f85\u68c0\u67e5",
  reconnect: "\u91cd\u65b0\u8fde\u63a5",
  advanced: "\u9ad8\u7ea7\u8bbe\u7f6e\uff1a\u7aef\u53e3\u3001\u6865\u63a5\u4ee4\u724c\u548c\u914d\u7f6e",
  portLabel: `WebSocket \u7aef\u53e3\uff08\u9ed8\u8ba4 ${DEFAULT_WS_PORT}\uff09`,
  savePort: "\u4fdd\u5b58\u7aef\u53e3\u5e76\u91cd\u8fde",
  resetPort: "\u6062\u590d\u9ed8\u8ba4\u7aef\u53e3",
  tokenLabel: "\u6865\u63a5\u4ee4\u724c\uff08\u53ef\u9009\uff09",
  tokenPlaceholder: "\u4e0e WLA_EXT_TOKEN \u4e00\u81f4\uff0c\u7559\u7a7a\u4e0d\u8ba4\u8bc1",
  saveToken: "\u4fdd\u5b58\u5e76\u91cd\u8fde",
  clearToken: "\u6e05\u9664",
  profileLabel: "\u914d\u7f6e ID\uff08\u53ef\u9009\uff0c\u7528\u4e8e\u9694\u79bb\u4e0d\u540c\u7684 Chrome \u914d\u7f6e\uff09",
  profilePlaceholder: "\u7559\u7a7a\u4f7f\u7528\u9ed8\u8ba4\u914d\u7f6e\uff0c\u4f8b\u5982 pro-1\u3001pro-2",
  saveProfile: "\u4fdd\u5b58\u914d\u7f6e\u5e76\u91cd\u8fde",
  resetProfile: "\u91cd\u7f6e",
};

function localizePopup() {
  if (document.documentElement) document.documentElement.lang = language;
  if (language === "en") return;
  document.title = "WebNeon \u6865\u63a5";
  for (const el of document.querySelectorAll("[data-i18n]")) {
    const label = zhLabels[el.getAttribute("data-i18n")];
    if (!label) continue;
    if (el.hasAttribute("placeholder")) el.placeholder = label;
    else el.textContent = label;
  }
}

const DISCONNECTED_GUIDE = t(
  "Local daemon is not running or port is unreachable. Open Start WebNeon.cmd or run wla open, then check the port.",
  "\u672c\u5730\u670d\u52a1\u672a\u542f\u52a8\u6216\u7aef\u53e3\u65e0\u6cd5\u8bbf\u95ee\u3002\u8bf7\u6253\u5f00 Start WebNeon.cmd \u6216\u8fd0\u884c wla open\uff0c\u518d\u6838\u5bf9\u7aef\u53e3\u3002"
);
const AUTH_FAILED_GUIDE = t(
  "Token authentication failed. Check the bridge token configured for WebNeon.",
  "\u4ee4\u724c\u8ba4\u8bc1\u5931\u8d25\u3002\u8bf7\u68c0\u67e5\u6865\u63a5\u4ee4\u724c\u662f\u5426\u4e0e WebNeon \u4e2d\u7684\u8bbe\u7f6e\u4e00\u81f4\u3002"
);
const UNKNOWN = t("Unknown", "\u672a\u77e5");
const READ_FAILED = t("Failed to load setting", "\u8bfb\u53d6\u8bbe\u7f6e\u5931\u8d25");

let autoOpenedAuthSection = false;

function renderVersion() {
  const verEl = document.getElementById("version");
  if (!verEl) return;
  try {
    const manifest =
      typeof chrome !== "undefined" &&
      chrome.runtime &&
      typeof chrome.runtime.getManifest === "function"
        ? chrome.runtime.getManifest()
        : null;
    const raw = manifest && manifest.version ? String(manifest.version).trim() : "";
    verEl.textContent = manifest?.version_name || (raw ? "V" + raw : "");
  } catch (_) {
    verEl.textContent = "";
  }
}

function formatState(wsState) {
  switch (wsState) {
    case "connected":
      return { label: t("Connected", "\u5df2\u8fde\u63a5"), cls: "ok" };
    case "connecting":
      return { label: t("Connecting...", "\u6b63\u5728\u8fde\u63a5..."), cls: "warn" };
    case "disconnected":
      return { label: t("Disconnected", "\u5df2\u65ad\u5f00"), cls: "bad" };
    default:
      return { label: UNKNOWN, cls: "bad" };
  }
}

function formatHint(st) {
  if (st.wsState === "connected") {
    return { text: "", isInfo: false };
  }
  const rawErr = String(st.lastError || "");
  if (Number(st.lastCloseCode) === 4001 || /AUTH_FAILED/i.test(rawErr)) {
    return { text: AUTH_FAILED_GUIDE, isInfo: false };
  }
  if (st.wsState === "connecting" && !rawErr) {
    return { text: t("Connecting to WebNeon...", "\u6b63\u5728\u8fde\u63a5 WebNeon..."), isInfo: true };
  }
  if (/timeout|pong/i.test(rawErr)) {
    return {
      text: t("Heartbeat timeout: ", "\u5fc3\u8df3\u8d85\u65f6\uff1a") + DISCONNECTED_GUIDE,
      isInfo: false,
    };
  }
  return { text: DISCONNECTED_GUIDE, isInfo: false };
}

function formatContractStatus(probe) {
  if (!probe?.status || probe.status === "pending") {
    return { label: t("Pending", zhLabels.pending), cls: "" };
  }
  switch (probe.status) {
    case "ok":
      return { label: t("OK", "\u6b63\u5e38"), cls: "ok" };
    case "degraded":
      return { label: t("Degraded", "\u5df2\u964d\u7ea7"), cls: "warn" };
    case "broken":
      return { label: t("Broken", "\u5df2\u5931\u6548"), cls: "bad" };
    default:
      return { label: UNKNOWN, cls: "" };
  }
}

function render(st) {
  const wsEl = document.getElementById("wsState");
  const stateInfo = formatState(st.wsState);
  wsEl.textContent = stateInfo.label;
  wsEl.className = "val " + stateInfo.cls;

  document.getElementById("port").textContent = String(st.port || DEFAULT_WS_PORT);
  const profEl = document.getElementById("profileId");
  if (profEl) {
    profEl.textContent = st.profileId ? String(st.profileId) : t("default", zhLabels.defaultProfile);
  }
  const wids = Array.isArray(st.workerWindowIds) ? st.workerWindowIds : [];
  document.getElementById("workerWin").textContent = wids.length
    ? wids.map(id => id === "unknown" ? UNKNOWN : id).join(", ")
    : t("None", zhLabels.none);
  document.getElementById("slots").textContent = st.slotCount === "unknown" ? UNKNOWN : String(st.slotCount || 0);

  const contractEl = document.getElementById("contractStatus");
  if (contractEl) {
    const cInfo = formatContractStatus(st.lastContractProbe);
    contractEl.textContent = cInfo.label;
    contractEl.className = cInfo.cls ? "val " + cInfo.cls : "val";
    if (st.lastContractProbe && st.lastContractProbe.adapterVersion) {
      const failed = [
        ...(st.lastContractProbe.failedCritical || []),
        ...(st.lastContractProbe.failedWarn || []),
      ];
      contractEl.title = failed.length
        ? `${st.lastContractProbe.adapterVersion}: ${failed.join(", ")}`
        : st.lastContractProbe.adapterVersion;
    } else {
      contractEl.title = "";
    }
  }

  const errEl = document.getElementById("err");
  const hint = formatHint(st);
  errEl.textContent = hint.text;
  errEl.className = hint.isInfo ? "hint info" : "hint";

  if (Number(st.lastCloseCode) === 4001 && !autoOpenedAuthSection) {
    const advEl = document.getElementById("advancedSection");
    if (advEl) {
      advEl.open = true;
      autoOpenedAuthSection = true;
    }
  } else if (st.wsState === "connected") {
    autoOpenedAuthSection = false;
  }
}

function renderUnavailable() {
  const wsEl = document.getElementById("wsState");
  wsEl.textContent = formatState("disconnected").label;
  wsEl.className = "val bad";
  const errEl = document.getElementById("err");
  errEl.textContent = DISCONNECTED_GUIDE;
  errEl.className = "hint";
}

function refresh() {
  chrome.runtime.sendMessage({ type: "get_status" }, (resp) => {
    if (chrome.runtime.lastError || !resp) {
      renderUnavailable();
      return;
    }
    render(resp);
  });
}

const reconnectBtn = document.getElementById("reconnectBtn");
reconnectBtn.addEventListener("click", () => {
  reconnectBtn.disabled = true;
  reconnectBtn.textContent = t("Reconnecting...", "\u6b63\u5728\u91cd\u8fde...");
  chrome.runtime.sendMessage({ type: "reconnect" }, () => {
    void chrome.runtime.lastError;
    setTimeout(() => {
      reconnectBtn.disabled = false;
      reconnectBtn.textContent = t("Reconnect", zhLabels.reconnect);
      refresh();
    }, 400);
  });
});

function initPortControls() {
  const inputEl = document.getElementById("wsPortInput");
  const saveBtn = document.getElementById("savePortBtn");
  const resetBtn = document.getElementById("resetPortBtn");
  const statusEl = document.getElementById("portStatus");
  if (!inputEl || !saveBtn || !resetBtn || !statusEl) return;

  const setStatus = (text) => {
    statusEl.textContent = text;
  };

  if (chrome.storage && chrome.storage.local && typeof chrome.storage.local.get === "function") {
    chrome.storage.local.get(["port"], (res) => {
      if (chrome.runtime.lastError) return setStatus(READ_FAILED);
      const p = Number(res && res.port);
      const valid = Number.isInteger(p) && p >= 1024 && p <= 65535 ? p : DEFAULT_WS_PORT;
      inputEl.value = String(valid);
      setStatus(valid === DEFAULT_WS_PORT
        ? t(`Default port ${valid}`, `\u9ed8\u8ba4\u7aef\u53e3 ${valid}`)
        : t(`Custom port ${valid}`, `\u81ea\u5b9a\u4e49\u7aef\u53e3 ${valid}`));
    });
  } else {
    inputEl.value = String(DEFAULT_WS_PORT);
  }

  const applyPort = (rawVal) => {
    const parsed = Number(String(rawVal ?? "").trim());
    if (!Number.isInteger(parsed) || parsed < 1024 || parsed > 65535) {
      setStatus(t("Port must be an integer between 1024 and 65535",
        "\u7aef\u53e3\u5fc5\u987b\u662f 1024 \u5230 65535 \u4e4b\u95f4\u7684\u6574\u6570"));
      return;
    }
    saveBtn.disabled = true;
    resetBtn.disabled = true;
    chrome.runtime.sendMessage({ type: "set_port", port: parsed }, (resp) => {
      saveBtn.disabled = false;
      resetBtn.disabled = false;
      if (chrome.runtime.lastError || !resp || !resp.ok) {
        setStatus(t("Failed to save port", "\u4fdd\u5b58\u7aef\u53e3\u5931\u8d25"));
        return;
      }
      inputEl.value = String(resp.port || parsed);
      setStatus(t(`Saved port ${inputEl.value}`, `\u5df2\u4fdd\u5b58\u7aef\u53e3 ${inputEl.value}`));
      setTimeout(refresh, 400);
    });
  };

  saveBtn.addEventListener("click", () => applyPort(inputEl.value));
  resetBtn.addEventListener("click", () => applyPort(DEFAULT_WS_PORT));
}

function initTokenControls() {
  const inputEl = document.getElementById("extTokenInput");
  const saveBtn = document.getElementById("saveTokenBtn");
  const clearBtn = document.getElementById("clearTokenBtn");
  const statusEl = document.getElementById("tokenStatus");
  if (!inputEl || !saveBtn || !clearBtn || !statusEl) return;

  const setStatus = (text) => {
    statusEl.textContent = text;
  };

  if (chrome.storage && chrome.storage.local && typeof chrome.storage.local.get === "function") {
    chrome.storage.local.get(["extToken"], (res) => {
      if (chrome.runtime.lastError) return setStatus(READ_FAILED);
      const saved = res && typeof res.extToken === "string" ? res.extToken.trim() : "";
      inputEl.value = saved;
      setStatus(saved
        ? t("Token configured", "\u5df2\u8bbe\u7f6e\u4ee4\u724c")
        : t("Not set (no auth)", "\u672a\u8bbe\u7f6e\uff08\u4e0d\u8ba4\u8bc1\uff09"));
    });
  }

  const applyToken = (nextVal) => {
    saveBtn.disabled = true;
    clearBtn.disabled = true;
    chrome.runtime.sendMessage({ type: "set_ext_token", token: nextVal }, (resp) => {
      saveBtn.disabled = false;
      clearBtn.disabled = false;
      if (chrome.runtime.lastError || !resp || !resp.ok) {
        setStatus(t("Save failed", "\u4fdd\u5b58\u5931\u8d25"));
        return;
      }
      inputEl.value = nextVal.trim();
      setStatus(resp.hasExtToken
        ? t("Saved token", "\u5df2\u4fdd\u5b58\u4ee4\u724c")
        : t("Token cleared", "\u5df2\u6e05\u9664\u4ee4\u724c"));
      setTimeout(refresh, 400);
    });
  };

  saveBtn.addEventListener("click", () => applyToken(inputEl.value || ""));
  clearBtn.addEventListener("click", () => applyToken(""));
}

function initProfileControls() {
  const inputEl = document.getElementById("profileIdInput");
  const saveBtn = document.getElementById("saveProfileBtn");
  const resetBtn = document.getElementById("resetProfileBtn");
  const statusEl = document.getElementById("profileStatus");
  if (!inputEl || !saveBtn || !resetBtn || !statusEl) return;

  const setStatus = (text) => {
    statusEl.textContent = text;
  };

  if (chrome.storage && chrome.storage.local && typeof chrome.storage.local.get === "function") {
    chrome.storage.local.get(["profileId"], (res) => {
      if (chrome.runtime.lastError) return setStatus(READ_FAILED);
      const saved = res && typeof res.profileId === "string" ? res.profileId.trim() : "";
      inputEl.value = saved;
      setStatus(saved
        ? t(`Isolated profile: ${saved}`, `\u9694\u79bb\u914d\u7f6e\uff1a${saved}`)
        : t("Default profile", "\u9ed8\u8ba4\u914d\u7f6e"));
    });
  }

  const applyProfile = (nextVal) => {
    saveBtn.disabled = true;
    resetBtn.disabled = true;
    chrome.runtime.sendMessage({ type: "set_profile_id", profileId: nextVal }, (resp) => {
      saveBtn.disabled = false;
      resetBtn.disabled = false;
      if (chrome.runtime.lastError || !resp || !resp.ok) {
        const invalid = /profileId must be|INVALID_PROFILE_ID/i.test(resp?.error || "");
        setStatus(invalid
          ? t("Profile ID: use 2-48 letters (A-Z, a-z), digits, '-' or '_'. Start with a letter or digit.",
            "\u914d\u7f6e ID \u9700\u4e3a 2-48 \u4f4d\uff0c\u4ec5\u9650\u82f1\u6587\u5b57\u6bcd\u3001\u6570\u5b57\u3001- \u548c _\uff0c\u4e14\u4ee5\u5b57\u6bcd\u6216\u6570\u5b57\u5f00\u5934\u3002")
          : t("Failed to save profile ID", "\u4fdd\u5b58\u914d\u7f6e ID \u5931\u8d25"));
        return;
      }
      inputEl.value = resp.profileId || "";
      setStatus(resp.profileId
        ? t(`Saved profile ${resp.profileId}`, `\u5df2\u4fdd\u5b58\u914d\u7f6e ${resp.profileId}`)
        : t("Default profile restored", "\u5df2\u6062\u590d\u9ed8\u8ba4\u914d\u7f6e"));
      setTimeout(refresh, 400);
    });
  };

  saveBtn.addEventListener("click", () => applyProfile(inputEl.value || ""));
  resetBtn.addEventListener("click", () => applyProfile(""));
}

localizePopup();
renderVersion();
initPortControls();
initTokenControls();
initProfileControls();
refresh();
setInterval(refresh, 1500);
