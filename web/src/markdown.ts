import katex from "katex";
import { tr, type Lang } from "./i18n";

function escapeHtml(raw: string): string {
  return raw
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&#39;");
}

function isSafeHref(escapedUrl: string): boolean {
  const trimmed = escapedUrl.trim();
  if (!trimmed || trimmed.includes("\0")) return false;
  return /^(?:https?:\/\/|mailto:)/i.test(trimmed);
}

function renderLatex(tex: string, displayMode: boolean): string {
  const cleaned = tex.trim();
  if (!cleaned) return "";
  try {
    const html = katex.renderToString(cleaned, {
      displayMode,
      output: "mathml",
      throwOnError: false,
      strict: "ignore",
      trust: false,
    });
    return displayMode
      ? `<div class="md-math-block">${html}</div>`
      : `<span class="md-math-inline">${html}</span>`;
  } catch {
    return displayMode
      ? `<pre class="md-math-fallback"><code>${escapeHtml(cleaned)}</code></pre>`
      : `<code class="md-math-fallback">${escapeHtml(cleaned)}</code>`;
  }
}

function applyEmphasis(text: string): string {
  let out = text;
  out = out.replace(/\*\*\*(?!\s)([^*]+?)(?<!\s)\*\*\*/g, "<strong><em>$1</em></strong>");
  out = out.replace(/\*\*(?!\s)((?:[^*]|\*(?!\*))+?)(?<!\s)\*\*/g, "<strong>$1</strong>");
  out = out.replace(/(?<!\*)\*(?!\s)([^*]+?)(?<!\s)\*(?!\*)/g, "<em>$1</em>");
  out = out.replace(/~~(?!\s)([^~]+?)(?<!\s)~~/g, "<del>$1</del>");
  return out;
}

function sanitizeCodeLang(raw: string): string {
  const token = raw.trim().split(/\s+/)[0] ?? "";
  return /^[a-zA-Z0-9_+#.-]+$/.test(token) ? token : "";
}

function renderCodeBlock(codeText: string, rawLang: string, lang: Lang): string {
  const safeLang = sanitizeCodeLang(rawLang);
  const cls = safeLang ? ` class="lang-${safeLang}"` : "";
  const label = safeLang || tr(lang, "code", "\u4ee3\u7801");
  return (
    `<div class="md-code-wrap">` +
    `<div class="md-code-head">` +
    `<span class="md-code-lang">${escapeHtml(label)}</span>` +
    `<button type="button" class="md-code-copy" data-copy-code="1" title="${tr(lang, "Copy code", "\u590d\u5236\u4ee3\u7801")}">${tr(lang, "Copy", "\u590d\u5236")}</button>` +
    `</div>` +
    `<pre><code${cls}>${escapeHtml(codeText)}</code></pre>` +
    `</div>`
  );
}

/**
 * Linear-time O(n) Markdown link replacement [label](url) supporting one level
 * of balanced parentheses in URLs without catastrophic regex backtracking.
 */
function replaceMarkdownLinks(input: string, linkTokens: string[]): string {
  let result = "";
  let i = 0;
  const len = input.length;

  while (i < len) {
    const openBracket = input.indexOf("[", i);
    if (openBracket === -1) {
      result += input.slice(i);
      break;
    }

    let closeBracket = openBracket + 1;
    while (closeBracket < len && input[closeBracket] !== "]" && input[closeBracket] !== "[") {
      closeBracket++;
    }
    if (closeBracket >= len || input[closeBracket] !== "]" || closeBracket === openBracket + 1) {
      result += input.slice(i, openBracket + 1);
      i = openBracket + 1;
      continue;
    }
    if (closeBracket + 1 >= len || input[closeBracket + 1] !== "(") {
      result += input.slice(i, closeBracket + 1);
      i = closeBracket + 1;
      continue;
    }

    let p = closeBracket + 2;
    let depth = 1;
    let validUrl = true;
    while (p < len && depth > 0) {
      const ch = input[p];
      if (ch === " " || ch === "\t" || ch === "\n" || ch === "\r") {
        validUrl = false;
        break;
      }
      if (ch === "(") {
        depth++;
      } else if (ch === ")") {
        depth--;
        if (depth === 0) break;
      }
      p++;
    }

    if (!validUrl || depth !== 0 || p === closeBracket + 2) {
      result += input.slice(i, closeBracket + 2);
      i = closeBracket + 2;
      continue;
    }

    const label = input.slice(openBracket + 1, closeBracket);
    const rawUrl = input.slice(closeBracket + 2, p);
    result += input.slice(i, openBracket);
    if (isSafeHref(rawUrl)) {
      const idx = linkTokens.length;
      const renderedLabel = applyEmphasis(label);
      linkTokens.push(
        `<a href="${rawUrl.trim()}" target="_blank" rel="noopener noreferrer">${renderedLabel}</a>`
      );
      result += `\0L${idx}\0`;
    } else {
      result += input.slice(openBracket, p + 1);
    }
    i = p + 1;
  }

  return result;
}

/**
 * Extracts inline math ($...$ and \(...\)) before HTML escaping so LaTeX backslashes
 * and comparison operators (<, >) are preserved verbatim for KaTeX.
 */
function extractInlineMath(raw: string, mathTokens: string[]): string {
  let out = "";
  let i = 0;
  const n = raw.length;
  while (i < n) {
    // Preserve escaped dollar signs \$ as literal $
    if (raw[i] === "\\" && i + 1 < n && raw[i + 1] === "$") {
      out += "$";
      i += 2;
      continue;
    }
    // \( ... \) inline math
    if (raw[i] === "\\" && i + 1 < n && raw[i + 1] === "(") {
      const end = raw.indexOf("\\)", i + 2);
      if (end > i + 2) {
        const idx = mathTokens.length;
        mathTokens.push(renderLatex(raw.slice(i + 2, end), false));
        out += `\0M${idx}\0`;
        i = end + 2;
        continue;
      }
    }
    // $$ ... $$ inline display math on a single line
    if (raw[i] === "$" && i + 1 < n && raw[i + 1] === "$") {
      const end = raw.indexOf("$$", i + 2);
      if (end > i + 2) {
        const idx = mathTokens.length;
        mathTokens.push(renderLatex(raw.slice(i + 2, end), true));
        out += `\0M${idx}\0`;
        i = end + 2;
        continue;
      }
    }
    // $ ... $ inline math (avoid currency like "$100 to $200")
    if (raw[i] === "$" && (i === 0 || raw[i - 1] !== "\\")) {
      const next = i + 1 < n ? raw[i + 1] : "";
      if (next && next !== " " && next !== "\t" && next !== "$") {
        let j = i + 1;
        let found = -1;
        while (j < n) {
          if (raw[j] === "\\" && j + 1 < n) {
            j += 2;
            continue;
          }
          if (raw[j] === "$") {
            const prev = raw[j - 1];
            const after = j + 1 < n ? raw[j + 1] : "";
            if (prev !== " " && prev !== "\t" && !/^\d$/.test(after)) {
              found = j;
            }
            break;
          }
          j++;
        }
        if (found > i + 1) {
          const inner = raw.slice(i + 1, found);
          // Skip likely bare dollar currency ranges such as "$10 and $20"
          if (!/^\d[\d,.]*(?:\s+\S+)+\s*$/.test(inner)) {
            const idx = mathTokens.length;
            mathTokens.push(renderLatex(inner, false));
            out += `\0M${idx}\0`;
            i = found + 1;
            continue;
          }
        }
      }
    }
    out += raw[i];
    i++;
  }
  return out;
}

function renderInline(line: string): string {
  const safeLine = line.replace(/\0/g, "");

  // Protect inline code spans FIRST so $ inside `code` is never parsed as math.
  const codeTokens: string[] = [];
  const withCodePlaceholders = safeLine.replace(/`([^`]+)`/g, (_m, code: string) => {
    const idx = codeTokens.length;
    codeTokens.push(`<code>${escapeHtml(code)}</code>`);
    return `\0C${idx}\0`;
  });

  const mathTokens: string[] = [];
  const withMathPlaceholders = extractInlineMath(withCodePlaceholders, mathTokens);

  let out = escapeHtml(withMathPlaceholders);

  const linkTokens: string[] = [];
  out = replaceMarkdownLinks(out, linkTokens);

  out = applyEmphasis(out);

  if (linkTokens.length > 0) {
    out = out.replace(/\0L(\d+)\0/g, (_m, idx: string) => linkTokens[Number(idx)] ?? "");
  }
  if (mathTokens.length > 0) {
    out = out.replace(/\0M(\d+)\0/g, (_m, idx: string) => mathTokens[Number(idx)] ?? "");
  }
  if (codeTokens.length > 0) {
    out = out.replace(/\0C(\d+)\0/g, (_m, idx: string) => codeTokens[Number(idx)] ?? "");
  }
  return out;
}

function splitTableRow(raw: string): string[] {
  let line = raw.trim();
  if (line.startsWith("|")) line = line.slice(1);
  if (line.endsWith("|") && !line.endsWith("\\|")) line = line.slice(0, -1);
  const cells: string[] = [];
  let cur = "";
  for (let i = 0; i < line.length; i++) {
    if (line[i] === "\\" && i + 1 < line.length && line[i + 1] === "|") {
      cur += "|";
      i++;
      continue;
    }
    if (line[i] === "|") {
      cells.push(cur.trim());
      cur = "";
      continue;
    }
    cur += line[i];
  }
  cells.push(cur.trim());
  return cells;
}

function parseTableDelimiter(raw: string): Array<"left" | "center" | "right"> | null {
  const trimmed = raw.trim();
  if (!trimmed.includes("|")) return null;
  if (!/^\|?\s*:?-{3,}:?\s*(\|\s*:?-{3,}:?\s*)*\|?$/.test(trimmed)) return null;
  const parts = splitTableRow(trimmed);
  if (parts.length === 0) return null;
  const aligns: Array<"left" | "center" | "right"> = [];
  for (const part of parts) {
    const cell = part.trim();
    if (!/^:?-{3,}:?$/.test(cell)) return null;
    const left = cell.startsWith(":");
    const right = cell.endsWith(":");
    aligns.push(left && right ? "center" : right ? "right" : "left");
  }
  return aligns;
}

function isTableCandidate(raw: string): boolean {
  const trimmed = raw.trim();
  return trimmed.includes("|") && !trimmed.startsWith("```");
}

export function renderMarkdown(source: string, lang: Lang = "en"): string {
  const lines = source.replace(/\r\n/g, "\n").split("\n");
  const html: string[] = [];
  let codeFenceLen = 0;
  let codeLang = "";
  let codeBuf: string[] = [];
  let mathDelim: "$$" | "\\[" | null = null;
  let mathBuf: string[] = [];
  let quoteBuf: string[] = [];
  const listStack: Array<{ tag: "ul" | "ol"; indent: number }> = [];

  const closeListsTo = (minIndent: number) => {
    while (listStack.length > 0 && listStack[listStack.length - 1].indent > minIndent) {
      const top = listStack.pop()!;
      html.push(`</${top.tag}>`);
    }
  };

  const closeAllLists = () => {
    while (listStack.length > 0) {
      const top = listStack.pop()!;
      html.push(`</${top.tag}>`);
    }
  };

  const flushQuote = () => {
    if (quoteBuf.length === 0) return;
    html.push(`<blockquote>${quoteBuf.map((q) => renderInline(q)).join("<br/>")}</blockquote>`);
    quoteBuf = [];
  };

  for (let i = 0; i < lines.length; i++) {
    const line = lines[i];

    // Inside fenced code block
    if (codeFenceLen > 0) {
      const closeFence = line.match(/^\s*(`{3,})\s*$/);
      if (closeFence && closeFence[1].length >= codeFenceLen) {
        html.push(renderCodeBlock(codeBuf.join("\n"), codeLang, lang));
        codeFenceLen = 0;
        codeLang = "";
        codeBuf = [];
        continue;
      }
      codeBuf.push(line);
      continue;
    }

    // Inside multi-line display math block ($$ ... $$ or \[ ... \])
    if (mathDelim !== null) {
      const closeToken = mathDelim === "$$" ? "$$" : "\\]";
      const trimmed = line.trim();
      if (trimmed === closeToken) {
        html.push(renderLatex(mathBuf.join("\n"), true));
        mathDelim = null;
        mathBuf = [];
        continue;
      }
      if (trimmed.endsWith(closeToken)) {
        mathBuf.push(trimmed.slice(0, -closeToken.length));
        html.push(renderLatex(mathBuf.join("\n"), true));
        mathDelim = null;
        mathBuf = [];
        continue;
      }
      mathBuf.push(line);
      continue;
    }

    // Open fenced code block
    const openFence = line.match(/^\s*(`{3,})(.*)$/);
    if (openFence && !openFence[2].includes("`")) {
      flushQuote();
      closeAllLists();
      codeFenceLen = openFence[1].length;
      codeLang = openFence[2].trim();
      codeBuf = [];
      continue;
    }

    const trimmed = line.trim();

    // Display math blocks: $$ ... $$ or \[ ... \]
    if (trimmed === "$$" || trimmed === "\\[") {
      flushQuote();
      closeAllLists();
      mathDelim = trimmed === "$$" ? "$$" : "\\[";
      mathBuf = [];
      continue;
    }
    if (trimmed.startsWith("$$") && trimmed.endsWith("$$") && trimmed.length > 4) {
      flushQuote();
      closeAllLists();
      html.push(renderLatex(trimmed.slice(2, -2), true));
      continue;
    }
    if (trimmed.startsWith("\\[") && trimmed.endsWith("\\]") && trimmed.length > 4) {
      flushQuote();
      closeAllLists();
      html.push(renderLatex(trimmed.slice(2, -2), true));
      continue;
    }

    if (trimmed === "") {
      flushQuote();
      closeAllLists();
      continue;
    }

    // Blockquotes (merge consecutive > lines)
    if (trimmed.startsWith("> ") || trimmed === ">") {
      closeAllLists();
      quoteBuf.push(trimmed.length > 1 ? trimmed.slice(2) : "");
      continue;
    }
    flushQuote();

    // GFM Markdown table
    if (isTableCandidate(line) && i + 1 < lines.length) {
      const aligns = parseTableDelimiter(lines[i + 1]);
      if (aligns) {
        const headers = splitTableRow(line);
        if (headers.length > 0 && (headers.length === aligns.length || headers.length >= 2)) {
          closeAllLists();
          const colCount = Math.max(headers.length, aligns.length);
          const thCells = Array.from({ length: colCount }, (_, idx) => {
            const align = aligns[idx] || "left";
            const style = align === "left" ? "" : ` style="text-align:${align}"`;
            return `<th${style}>${renderInline(headers[idx] ?? "")}</th>`;
          }).join("");
          const bodyRows: string[] = [];
          let j = i + 2;
          while (j < lines.length) {
            const rowLine = lines[j];
            const rowTrim = rowLine.trim();
            if (
              rowTrim === "" ||
              rowTrim.startsWith("```") ||
              /^#{1,6}\s+/.test(rowTrim) ||
              !rowTrim.includes("|")
            ) {
              break;
            }
            const cells = splitTableRow(rowLine);
            const tdCells = Array.from({ length: colCount }, (_, idx) => {
              const align = aligns[idx] || "left";
              const style = align === "left" ? "" : ` style="text-align:${align}"`;
              return `<td${style}>${renderInline(cells[idx] ?? "")}</td>`;
            }).join("");
            bodyRows.push(`<tr>${tdCells}</tr>`);
            j++;
          }
          const tbody = bodyRows.length > 0 ? `<tbody>${bodyRows.join("")}</tbody>` : "";
          html.push(
            `<div class="md-table-wrap"><table class="md-table"><thead><tr>${thCells}</tr></thead>${tbody}</table></div>`
          );
          i = j - 1;
          continue;
        }
      }
    }

    if (/^---+$/.test(trimmed) || /^\*\*\*+$/.test(trimmed)) {
      closeAllLists();
      html.push("<hr/>");
      continue;
    }

    const heading = trimmed.match(/^(#{1,6})\s+(.+)$/);
    if (heading) {
      closeAllLists();
      const lvl = heading[1].length;
      html.push(`<h${lvl}>${renderInline(heading[2])}</h${lvl}>`);
      continue;
    }

    const indent = (line.match(/^(\s*)/)?.[1] || "").replace(/\t/g, "  ").length;
    const bullet = trimmed.match(/^[-*+]\s+(.+)$/);
    if (bullet) {
      closeListsTo(indent);
      const top = listStack[listStack.length - 1];
      if (!top || top.indent < indent) {
        html.push("<ul>");
        listStack.push({ tag: "ul", indent });
      } else if (top.tag !== "ul") {
        html.push(`</${top.tag}>`);
        listStack.pop();
        html.push("<ul>");
        listStack.push({ tag: "ul", indent });
      }
      html.push(`<li>${renderInline(bullet[1])}</li>`);
      continue;
    }

    const ordered = trimmed.match(/^(\d+)\.\s+(.+)$/);
    if (ordered) {
      closeListsTo(indent);
      const top = listStack[listStack.length - 1];
      const startNum = Number.parseInt(ordered[1], 10);
      const openOl = startNum !== 1 && Number.isFinite(startNum) ? `<ol start="${startNum}">` : "<ol>";
      if (!top || top.indent < indent) {
        html.push(openOl);
        listStack.push({ tag: "ol", indent });
      } else if (top.tag !== "ol") {
        html.push(`</${top.tag}>`);
        listStack.pop();
        html.push(openOl);
        listStack.push({ tag: "ol", indent });
      }
      html.push(`<li>${renderInline(ordered[2])}</li>`);
      continue;
    }

    closeAllLists();
    html.push(`<p>${renderInline(line)}</p>`);
  }

  flushQuote();
  closeAllLists();
  if (mathDelim !== null && mathBuf.length > 0) {
    html.push(renderLatex(mathBuf.join("\n"), true));
  }
  if (codeFenceLen > 0) {
    html.push(renderCodeBlock(codeBuf.join("\n"), codeLang, lang));
  }
  return html.join("\n");
}
