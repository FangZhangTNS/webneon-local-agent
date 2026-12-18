import test from "node:test";
import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";
import { createMockDOM, manifestJSON, popupSource } from "./test_dom_harness.mjs";

const html = fs.readFileSync(new URL("./popup.html", import.meta.url), "utf8");

function popup({ getUILanguage, navigator, saved = {}, readError = null } = {}) {
  const { documentObj: document, docRoot, body, el } = createMockDOM();
  document.documentElement = docRoot;
  document.title = html.match(/<title>([^<]+)<\/title>/)[1];
  // Read the actual labels and controls so missing translation hooks fail the test.
  for (const [, tag, attrs, text] of html.matchAll(/<(span|div|label|input|button|details|summary)\b([^>]*)>([^<]*)/g)) {
    const props = Object.fromEntries([...attrs.matchAll(/([\w-]+)="([^"]*)"/g)].map(m => [m[1], m[2]]));
    const node = el(tag, props, text.trim().replaceAll("&amp;", "&"));
    if (props.placeholder) node.placeholder = props.placeholder;
    body.appendChild(node);
  }
  const requests = [];
  const runtime = {
    getManifest: () => manifestJSON,
    sendMessage: (req, cb) => requests.push({ req: { ...req }, cb }),
  };
  const chrome = {
    i18n: getUILanguage && { getUILanguage },
    runtime,
    storage: { local: { get(_keys, cb) {
      runtime.lastError = readError;
      cb(saved);
      runtime.lastError = null;
    } } },
  };
  const ctx = vm.createContext({ document, navigator, chrome, setInterval() {}, setTimeout: fn => fn() });
  vm.runInContext(popupSource, ctx);
  function reply(expected, response) {
    const { req, cb } = requests.shift();
    assert.deepEqual(req, expected);
    cb(response);
  }
  const byId = document.getElementById;
  return { document, byId, text: id => byId(id).textContent, reply, requests, render: ctx.render };
}

test("popup prefers Chrome UI language and falls back to navigator, then English", () => {
  for (const [getUILanguage, navigator, expected] of [
    [() => "zh-Hans-CN", { language: "en-US" }, "zh-CN"],
    [() => "en-GB", { language: "zh-CN" }, "en"],
    [() => "fr", { language: "zh-CN" }, "en"],
    [() => "  ", { language: "zh-TW" }, "zh-CN"],
    [() => { throw new Error("unavailable"); }, { language: "zh" }, "zh-CN"],
    [undefined, { languages: ["ZH_CN"] }, "zh-CN"],
    [undefined, undefined, "en"],
  ]) {
    const { document, text } = popup({ getUILanguage, navigator });
    assert.equal(document.documentElement.lang, expected);
    assert.equal(document.title, expected === "en" ? "WebNeon Bridge" : "WebNeon \u6865\u63a5");
    assert.equal(text("wsState"), expected === "en" ? "Checking..." : "\u6b63\u5728\u68c0\u67e5...");
  }
});

test("popup localizes every visible label and placeholder, keeping identifiers intact", () => {
  const { document, byId, text } = popup({ getUILanguage: () => "zh-CN" });
  for (const node of document.body.children) {
    const value = node.placeholder || node.textContent;
    if (node.id !== "version" && value && !/^\d+$/.test(value)) {
      assert.match(value, /\p{Script=Han}/u, node.id || value);
    }
  }
  assert.equal(text("version"), manifestJSON.version_name);
  assert.equal(byId("wsPortInput").placeholder, "17325");
  assert.match(byId("extTokenInput").placeholder, /WLA_EXT_TOKEN/);
  assert.match(byId("profileIdInput").placeholder, /pro-1/);
  assert.match(text("portStatus"), /\u9ed8\u8ba4.*17325/);
  assert.match(text("tokenStatus"), /\u672a\u8bbe\u7f6e/);
  assert.equal(text("profileStatus"), "\u9ed8\u8ba4\u914d\u7f6e");
});

for (const lang of ["en", "zh-CN"]) {
  const localized = (en, zh) => lang === "en" ? en : zh;
  const getUILanguage = () => lang;
  test(`popup connection, diagnostics and reconnect in ${lang}`, () => {
    const { byId, text, reply, render } = popup({ getUILanguage });
    reply({ type: "get_status" }, undefined);
    assert.equal(text("wsState"), localized("Disconnected", "\u5df2\u65ad\u5f00"));
    assert.match(text("err"), localized(/Local daemon.*Start WebNeon\.cmd.*wla open/, /\u672c\u5730\u670d\u52a1.*Start WebNeon\.cmd.*wla open/));
    assert.doesNotMatch(text("err"), /wla serve/);
    render({ wsState: "connecting" });
    assert.equal(text("wsState"), localized("Connecting...", "\u6b63\u5728\u8fde\u63a5..."));
    assert.match(text("err"), localized(/Connecting to WebNeon/, /\u6b63\u5728\u8fde\u63a5 WebNeon/));
    assert.equal(byId("err").className, "hint info");
    assert.equal(text("workerWin"), localized("None", "\u65e0"));
    assert.equal(text("profileId"), localized("default", "\u9ed8\u8ba4"));
    assert.equal(text("contractStatus"), localized("Pending", "\u5f85\u68c0\u67e5"));
    render({ wsState: "disconnected", lastError: "WebSocket pong timeout" });
    assert.match(text("err"), localized(/Heartbeat timeout/, /\u5fc3\u8df3\u8d85\u65f6/));
    render({ wsState: "disconnected", lastCloseCode: 4001 });
    assert.match(text("err"), localized(/Token authentication failed/, /\u4ee4\u724c\u8ba4\u8bc1\u5931\u8d25/));
    assert.equal(byId("advancedSection").open, true);
    render({ workerWindowIds: ["unknown"], slotCount: "unknown" });
    for (const id of ["workerWin", "slots", "wsState"]) {
      assert.equal(text(id), localized("Unknown", "\u672a\u77e5"));
    }
    for (const [status, label, cls] of [
      ["ok", localized("OK", "\u6b63\u5e38"), "ok"],
      ["degraded", localized("Degraded", "\u5df2\u964d\u7ea7"), "warn"],
      ["broken", localized("Broken", "\u5df2\u5931\u6548"), "bad"],
    ]) {
      render({ wsState: "connected", profileId: "pro-1", workerWindowIds: [7, 9],
        lastContractProbe: { status, adapterVersion: "v1", failedWarn: ["mode.switcher"] } });
      assert.equal(text("contractStatus"), label);
      assert.equal(byId("contractStatus").className, `val ${cls}`);
      assert.equal(byId("contractStatus").title, "v1: mode.switcher");
    }
    assert.equal(text("wsState"), localized("Connected", "\u5df2\u8fde\u63a5"));
    assert.equal(text("profileId"), "pro-1");
    assert.equal(text("workerWin"), "7, 9");
    assert.equal(text("err"), "");
    byId("reconnectBtn").click();
    assert.equal(text("reconnectBtn"), localized("Reconnecting...", "\u6b63\u5728\u91cd\u8fde..."));
    reply({ type: "reconnect" }, { ok: true });
    assert.equal(text("reconnectBtn"), localized("Reconnect", "\u91cd\u65b0\u8fde\u63a5"));
    reply({ type: "get_status" }, { wsState: "connected" });
  });

  test(`popup settings, validation and save feedback in ${lang}`, () => {
    const saved = { port: 18444, profileId: "pro-1", extToken: "fixture" };
    const { byId, text, reply, requests } = popup({ getUILanguage, saved });
    reply({ type: "get_status" }, { wsState: "connected" });
    assert.match(text("portStatus"), localized(/Custom port 18444/, /\u81ea\u5b9a\u4e49\u7aef\u53e3 18444/));
    assert.equal(text("tokenStatus"), localized("Token configured", "\u5df2\u8bbe\u7f6e\u4ee4\u724c"));
    assert.match(text("profileStatus"), localized(/Isolated profile: pro-1/, /\u9694\u79bb\u914d\u7f6e.*pro-1/));
    byId("wsPortInput").value = "80";
    byId("savePortBtn").click();
    assert.equal(requests.length, 0);
    assert.match(text("portStatus"), localized(/integer.*1024.*65535/, /1024.*65535.*\u6574\u6570/));
    byId("profileIdInput").value = "-x";
    byId("saveProfileBtn").click();
    reply({ type: "set_profile_id", profileId: "-x" }, { ok: false, error: "profileId must be 2-48 ASCII letters, digits, '-' or '_'" });
    assert.match(text("profileStatus"), localized(/Profile ID.*2-48.*Start/, /\u914d\u7f6e ID.*2-48.*\u5f00\u5934/));

    const failed = popup({ getUILanguage, readError: { message: "storage unavailable" } });
    for (const [field, input, value, request, response, reset, resetRequest, resetResponse] of [
      ["Port", "wsPortInput", "18555", { type: "set_port", port: 18555 }, { port: 18555 },
        "resetPortBtn", { type: "set_port", port: 17325 }, { port: 17325 }],
      ["Token", "extTokenInput", "fixture", { type: "set_ext_token", token: "fixture" }, { hasExtToken: true },
        "clearTokenBtn", { type: "set_ext_token", token: "" }, { hasExtToken: false }],
      ["Profile", "profileIdInput", "pro-2", { type: "set_profile_id", profileId: "pro-2" }, { profileId: "pro-2" },
        "resetProfileBtn", { type: "set_profile_id", profileId: "" }, { profileId: "" }],
    ]) {
      const status = field.toLowerCase() + "Status";
      assert.equal(failed.text(status), localized("Failed to load setting", "\u8bfb\u53d6\u8bbe\u7f6e\u5931\u8d25"));
      byId(input).value = value;
      const save = byId(`save${field}Btn`);
      save.click();
      reply(request, { ok: false, error: "internal detail" });
      assert.match(text(status), localized(/failed/i, /\u5931\u8d25/));
      assert.equal(save.disabled, false);
      save.click();
      reply(request, { ok: true, ...response });
      assert.match(text(status), localized(/^Saved /, /^\u5df2\u4fdd\u5b58/));
      assert.doesNotMatch(text(status), /fixture/);
      reply({ type: "get_status" }, { wsState: "connecting" });
      byId(reset).click();
      reply(resetRequest, { ok: true, ...resetResponse });
      assert.match(text(status), localized(/Saved port 17325|Token cleared|Default profile restored/, /\u5df2\u4fdd\u5b58\u7aef\u53e3 17325|\u5df2\u6e05\u9664\u4ee4\u724c|\u5df2\u6062\u590d\u9ed8\u8ba4\u914d\u7f6e/));
      assert.equal(byId(input).value, field === "Port" ? "17325" : "");
      reply({ type: "get_status" }, { wsState: "connected" });
      assert.doesNotMatch(text(status), /reconnecting|\u6b63\u5728\u91cd\u8fde/i);
    }
  });
}
