import test from "node:test";
import assert from "node:assert/strict";
import { createMockDOM, mountPageRuntime } from "./test_dom_harness.mjs";

function createArtifactEnv({ fetchImpl, onWindowOpen } = {}) {
  const domEnv = createMockDOM({
    url: "https://gemini.google.com/u/1/app/bcec63939e41cd0e",
    fetchImpl,
    onWindowOpen,
    withOverlayContainer: true,
  });
  const { sandbox, adapter, contracts } = mountPageRuntime(domEnv);
  return {
    body: domEnv.body,
    overlayContainer: domEnv.overlayContainer,
    el: domEnv.el,
    sandbox,
    contracts,
    adapter,
    listArtifacts: () => adapter.listArtifacts(),
    fetchArtifact: (u, n, p) => adapter.fetchArtifact(u, n, p),
  };
}

test("1. Expanded <generated-file-senna-preview> Export -> Download captures window.open DOCX bytes", async () => {
  const docxBytes = new Uint8Array([0x50, 0x4b, 0x03, 0x04, 0x14, 0x00, 0x06, 0x00]); // PK.. docx header
  const downloadUrl = "https://contribution.usercontent.google.com/download?id=john-wick-docx";
  let uninterceptedOpenCount = 0;

  const env = createArtifactEnv({
    onWindowOpen: () => {
      uninterceptedOpenCount++;
      return null;
    },
    fetchImpl: async (url) => {
      if (url === downloadUrl) {
        return {
          ok: true,
          status: 200,
          headers: {
            get: (k) => {
              const low = k.toLowerCase();
              if (low === "content-type")
                return "application/vnd.openxmlformats-officedocument.wordprocessingml.document";
              if (low === "content-disposition")
                return "attachment; filename*=UTF-8''%E7%BA%A6%E7%BF%B0%E5%A8%81%E5%85%8B%E7%9A%84%E6%95%85%E4%BA%8B.docx";
              return "";
            },
          },
          arrayBuffer: async () => docxBytes.buffer,
        };
      }
      return {
        ok: false,
        status: 404,
        headers: { get: () => "" },
        arrayBuffer: async () => new ArrayBuffer(0),
      };
    },
  });

  const { el, body, overlayContainer, sandbox } = env;
  const exportBtn = el("button", {}, "", [
    el("mat-icon", { fonticon: "file_export" }),
    el("span", {}, "\u5bfc\u51fa"),
    el("mat-icon", { fonticon: "keyboard_arrow_down" }),
  ]);
  exportBtn.addEventListener("click", () => {
    const driveItem = el(
      "button",
      { role: "menuitem", "aria-label": "\u5bfc\u51fa\u5230\u4e91\u7aef\u786c\u76d8" },
      "\u5bfc\u51fa\u5230\u4e91\u7aef\u786c\u76d8",
      [el("mat-icon", { fonticon: "add_to_drive" })]
    );
    driveItem.addEventListener("click", () => {
      throw new Error("should NOT click Add to Drive");
    });
    const dlItem = el("button", { role: "menuitem", "aria-label": "\u4e0b\u8f7d" }, "\u4e0b\u8f7d", [
      el("mat-icon", { fonticon: "download" }),
    ]);
    dlItem.addEventListener("click", () => {
      sandbox.window.open(downloadUrl, "_blank");
    });
    overlayContainer.appendChild(driveItem);
    overlayContainer.appendChild(dlItem);
  });

  const resp = el("model-response", {}, "", [
    el("generated-file", {}, "", [
      el("generated-file-senna-preview", {}, "", [
        el("div", { class: "senna-preview-container" }, "", [
          el("div", { class: "title", title: "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx" }, "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b"),
          el("gem-button", {}, "", [exportBtn]),
        ]),
      ]),
    ]),
  ]);
  body.appendChild(resp);

  const listed = env.listArtifacts();
  assert.equal(listed.artifacts.length, 1);
  assert.equal(listed.artifacts[0].kind, "generated_file");
  assert.equal(listed.artifacts[0].filename, "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx");
  assert.equal(listed.artifacts[0].hasExportBtn, true);

  const fetched = await env.fetchArtifact("", "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx", "");
  assert.equal(fetched.ok, true);
  assert.equal(fetched.source, "generated_file:window.open");
  assert.equal(fetched.filename, "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx");
  assert.equal(uninterceptedOpenCount, 0, "window.open must be intercepted without opening a real tab");
  assert.deepEqual(Buffer.from(fetched.base64, "base64"), Buffer.from(docxBytes));
});

test("2. Compact <generated-file> chip expands via \u6253\u5f00 button into senna-preview then downloads", async () => {
  const payload = Buffer.from("DOCX_CONTENT_EXPANDED");
  const downloadUrl = "https://contribution.usercontent.google.com/download?id=expanded";

  const env = createArtifactEnv({
    fetchImpl: async (url) => ({
      ok: url === downloadUrl,
      status: url === downloadUrl ? 200 : 404,
      headers: {
        get: () => "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
      },
      arrayBuffer: async () => payload.buffer.slice(payload.byteOffset, payload.byteOffset + payload.byteLength),
    }),
  });
  const { el, body, overlayContainer, sandbox } = env;

  const openBtn = el("button", { "aria-label": "\u6253\u5f00\u201c\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b\u201d" }, "\u6253\u5f00");
  const genFile = el("generated-file", {}, "", [
    el("div", { class: "chip-lr clickable" }, "", [
      el("div", { class: "file-name-lr", title: "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx" }, "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b"),
      el("div", { class: "file-type-lr" }, "DOCX"),
      el("gem-button", { class: "open-button" }, "", [openBtn]),
    ]),
  ]);

  openBtn.addEventListener("click", () => {
    const expBtn = el("button", {}, "\u5bfc\u51fa", [el("mat-icon", { fonticon: "file_export" })]);
    expBtn.addEventListener("click", () => {
      const dlBtn = el("button", { role: "menuitem" }, "\u4e0b\u8f7d", [
        el("mat-icon", { fonticon: "download" }),
      ]);
      dlBtn.addEventListener("click", () => sandbox.window.open(downloadUrl, "_blank"));
      overlayContainer.appendChild(dlBtn);
    });
    genFile.children = [
      el("generated-file-senna-preview", {}, "", [
        el("div", { class: "title", title: "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx" }, "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b"),
        expBtn,
      ]),
    ];
    genFile.children[0].parentElement = genFile;
  });

  body.appendChild(el("model-response", {}, "", [genFile]));

  const fetched = await env.fetchArtifact("", "", "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx");
  assert.equal(fetched.ok, true);
  assert.equal(fetched.filename, "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx");
  assert.equal(Buffer.from(fetched.base64, "base64").toString(), "DOCX_CONTENT_EXPANDED");
});

test("3. Multi-turn backward scan picks Turn 1 .docx over Turn 2 generated-image when Turn 3 has text only", async () => {
  const docxPayload = Buffer.from("REAL_DOCX_TURN1");
  const imgPayload = Buffer.from("FAKE_IMAGE_TURN2");
  const docxUrl = "https://contribution.usercontent.google.com/download?id=turn1";

  const env = createArtifactEnv({
    fetchImpl: async (url) => {
      const buf = url === docxUrl ? docxPayload : imgPayload;
      return {
        ok: true,
        status: 200,
        headers: { get: () => "application/octet-stream" },
        arrayBuffer: async () => buf.buffer.slice(buf.byteOffset, buf.byteOffset + buf.byteLength),
      };
    },
  });
  const { el, body, sandbox } = env;

  const directDlBtn = el("button", { "aria-label": "\u4e0b\u8f7d\u201c\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b\u201d" }, "", [
    el("mat-icon", { fonticon: "download" }),
  ]);
  directDlBtn.addEventListener("click", () => sandbox.window.open(docxUrl, "_blank"));
  body.appendChild(
    el("model-response", {}, "", [
      el("generated-file", {}, "", [
        el("div", { class: "file-name-lr", title: "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx" }, "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b"),
        el("div", { class: "file-type-lr" }, "DOCX"),
        el("gem-icon-button", { class: "download-icon-button" }, "", [directDlBtn]),
      ]),
    ])
  );

  body.appendChild(
    el("model-response", {}, "", [
      el("generated-image", {}, "", [
        el("single-image", {}, "", [
          el("img", {
            class: "image animate loaded",
            src: "blob:https://gemini.google.com/img-1",
            naturalWidth: 1376,
          }),
        ]),
      ]),
    ])
  );

  body.appendChild(el("model-response", {}, "@@DOWNLOAD \u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx"));

  const fetched = await env.fetchArtifact("", "", "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx");
  assert.equal(fetched.ok, true);
  assert.equal(fetched.filename, "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx");
  assert.equal(Buffer.from(fetched.base64, "base64").toString(), "REAL_DOCX_TURN1");
});

test("4. <generated-image> captures blob via download-generated-image-button even with immediate revokeObjectURL", async () => {
  const pngBytes = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);
  const env = createArtifactEnv();
  const { el, body, sandbox } = env;

  const dlImgBtn = el("button", { "aria-label": "\u4e0b\u8f7d\u5b8c\u6574\u5c3a\u5bf8\u7684\u56fe\u7247" }, "", [
    el("mat-icon", { fonticon: "download" }),
  ]);
  dlImgBtn.addEventListener("click", () => {
    const blob = new Blob([pngBytes], { type: "image/png" });
    const u = sandbox.URL.createObjectURL(blob);
    const a = sandbox.document.createElement("a");
    a.href = u;
    a.setAttribute("download", "neon_scene.png");
    a.click();
    sandbox.URL.revokeObjectURL(u);
  });

  body.appendChild(
    el("model-response", {}, "", [
      el("generated-image", {}, "", [
        el("download-generated-image-button", {}, "", [dlImgBtn]),
      ]),
    ])
  );

  const fetched = await env.fetchArtifact("", "", "neon_scene.png");
  assert.equal(fetched.ok, true);
  assert.equal(fetched.source, "generated_image:anchor.click");
  assert.equal(fetched.filename, "neon_scene.png");
  assert.deepEqual(Buffer.from(fetched.base64, "base64"), Buffer.from(pngBytes));
});

test("5. Canvas immersive-entry-chip opens side panel and downloads PDF instead of Google Slides", async () => {
  const pdfBytes = Buffer.from("%PDF-1.7 canvas");
  const env = createArtifactEnv();
  const { el, body, overlayContainer, sandbox } = env;

  const chip = el("immersive-entry-chip", { title: "\u67b6\u6784\u65b9\u6848" }, "\u67b6\u6784\u65b9\u6848");
  chip.addEventListener("click", () => {
    const expBtn = el("button", { "aria-label": "\u5bfc\u51fa" }, "\u5bfc\u51fa", [
      el("mat-icon", { fonticon: "file_export" }),
    ]);
    expBtn.addEventListener("click", () => {
      const slidesItem = el(
        "button",
        { role: "menuitem", value: "export_slides", "aria-label": "\u5bfc\u51fa\u5230 Google \u5e7b\u706f\u7247" },
        "\u5bfc\u51fa\u5230 Google \u5e7b\u706f\u7247"
      );
      const pdfItem = el(
        "button",
        { role: "menuitem", value: "download_pdf", "aria-label": "\u4e0b\u8f7d PDF" },
        "\u4e0b\u8f7d PDF"
      );
      pdfItem.addEventListener("click", () => {
        const blob = new Blob([pdfBytes], { type: "application/pdf" });
        const u = sandbox.URL.createObjectURL(blob);
        const a = sandbox.document.createElement("a");
        a.href = u;
        a.setAttribute("download", "architecture.pdf");
        a.click();
      });
      overlayContainer.appendChild(slidesItem);
      overlayContainer.appendChild(pdfItem);
    });
    body.appendChild(el("immersive-panel", {}, "", [expBtn]));
  });

  body.appendChild(el("model-response", {}, "", [chip]));

  const fetched = await env.fetchArtifact("", "", "architecture.pdf");
  assert.equal(fetched.ok, true);
  assert.equal(fetched.filename, "architecture.pdf");
  assert.equal(Buffer.from(fetched.base64, "base64").toString(), "%PDF-1.7 canvas");
});

test("6. Shadow DOM generated-file card and data: anchor link work cleanly", async () => {
  const env = createArtifactEnv();
  const { el, body } = env;

  const host = el("custom-artifact-host");
  const sr = host.attachShadow();
  sr.appendChild(
    el(
      "a",
      {
        href: "data:text/csv;base64," + Buffer.from("a,b\n1,2\n").toString("base64"),
        download: "metrics.csv",
      },
      "metrics.csv"
    )
  );
  body.appendChild(el("model-response", {}, "", [host]));

  const fetched = await env.fetchArtifact("", "metrics.csv", "");
  assert.equal(fetched.ok, true);
  assert.equal(fetched.filename, "metrics.csv");
  assert.equal(Buffer.from(fetched.base64, "base64").toString(), "a,b\n1,2\n");
});

test("7. Binary extension guard blocks code-block corruption and returns diagnostic ARTIFACT_NOT_FOUND", async () => {
  const env = createArtifactEnv();
  const { el, body } = env;
  body.appendChild(
    el("model-response", {}, "", [
      el("pre", {}, "", [el("code", {}, "print('hello world')")]),
    ])
  );

  const missDocx = await env.fetchArtifact("", "", "\u7ea6\u7ff0\u5a01\u514b\u7684\u6545\u4e8b.docx");
  assert.equal(missDocx.ok, false);
  assert.equal(missDocx.code, "ARTIFACT_NOT_FOUND");
  assert.match(missDocx.error, /DOM summary:.*respCount=1.*codeBlocks=1/);

  const okPy = await env.fetchArtifact("", "", "out.py");
  assert.equal(okPy.ok, true);
  assert.equal(okPy.source, "code_block");
  assert.equal(Buffer.from(okPy.base64, "base64").toString(), "print('hello world')");
});

test("8. Fallback-only artifact contracts ([data-test-id*='generated-file'] & download-generated-image-button) work cleanly", async () => {
  const pdfPayload = Buffer.from("%PDF-1.7 fallback-card");
  const pngBytes = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x01, 0x02]);
  const pdfUrl = "https://contribution.usercontent.google.com/download?id=fallback-pdf";

  const env = createArtifactEnv({
    fetchImpl: async (url) => ({
      ok: url === pdfUrl,
      status: url === pdfUrl ? 200 : 404,
      headers: { get: () => "application/pdf" },
      arrayBuffer: async () =>
        pdfPayload.buffer.slice(pdfPayload.byteOffset, pdfPayload.byteOffset + pdfPayload.byteLength),
    }),
  });
  const { el, body, sandbox } = env;

  const dlFileBtn = el("button", { "aria-label": "\u4e0b\u8f7d" }, "", [
    el("mat-icon", { fonticon: "download" }),
  ]);
  dlFileBtn.addEventListener("click", () => sandbox.window.open(pdfUrl, "_blank"));

  const dlImgBtn = el("button", { "aria-label": "\u4e0b\u8f7d\u56fe\u7247" }, "", [
    el("mat-icon", { fonticon: "download" }),
  ]);
  dlImgBtn.addEventListener("click", () => {
    const blob = new Blob([pngBytes], { type: "image/png" });
    const u = sandbox.URL.createObjectURL(blob);
    const a = sandbox.document.createElement("a");
    a.href = u;
    a.setAttribute("download", "fallback_img.png");
    a.click();
  });

  // Intentionally NO <model-response>, NO <generated-file>, NO <generated-image> — fallback contracts only!
  body.appendChild(
    el("div", { "data-test-id": "model-response-container-1" }, "", [
      el("div", { "data-test-id": "generated-file-card" }, "", [
        el("div", { class: "file-name-lr", title: "fallback_report.pdf" }, "fallback_report"),
        dlFileBtn,
      ]),
      el("download-generated-image-button", {}, "", [dlImgBtn]),
    ])
  );

  const listed = env.listArtifacts();
  assert.equal(listed.respCount, 1);
  assert.equal(listed.artifacts.length, 2);
  assert.equal(listed.artifacts[0].kind, "generated_file");
  assert.equal(listed.artifacts[0].filename, "fallback_report.pdf");
  assert.equal(listed.artifacts[1].kind, "generated_image");

  const fetchedPdf = await env.fetchArtifact("", "fallback_report.pdf", "");
  assert.equal(fetchedPdf.ok, true);
  assert.equal(Buffer.from(fetchedPdf.base64, "base64").toString(), "%PDF-1.7 fallback-card");

  const fetchedImg = await env.fetchArtifact("", "", "fallback_img.png");
  assert.equal(fetchedImg.ok, true);
  assert.deepEqual(Buffer.from(fetchedImg.base64, "base64"), Buffer.from(pngBytes));
});
