export type Lang = "en" | "zh";

export function normalizeLang(raw?: string | null, locale = globalThis.navigator?.language || "en"): Lang {
  if (raw === "en" || raw === "zh") return raw;
  return /^zh(?:[-_]|$)/i.test(locale) ? "zh" : "en";
}

export function tr(lang: Lang, en: string, zh: string): string {
  return lang === "zh" ? zh : en;
}

const labels: Record<string, [string, string]> = {
  active: ["Active", "\u5f53\u524d"], direct: ["Chat", "\u5bf9\u8bdd"], direct_archive: ["Archived", "\u5df2\u5f52\u6863"],
  ready: ["Ready", "\u5df2\u5c31\u7eea"], busy: ["Busy", "\u5360\u7528\u4e2d"],
  cooldown: ["Cooling down", "\u51b7\u5374\u4e2d"], exhausted: ["Quota exhausted", "\u989d\u5ea6\u5df2\u7528\u5b8c"],
  needs_login: ["Sign-in needed", "\u9700\u767b\u5f55"], disabled: ["Disabled", "\u5df2\u505c\u7528"],
  unknown: ["Unknown", "\u672a\u77e5"], ok: ["OK", "\u6b63\u5e38"], degraded: ["Degraded", "\u90e8\u5206\u5f02\u5e38"],
  pending: ["Pending", "\u5f85\u68c0\u67e5"], broken: ["Broken", "\u5df2\u5931\u6548"],
  opening: ["Opening", "\u6b63\u5728\u6253\u5f00"], waiting_webllm: ["Waiting for reply", "\u7b49\u5f85\u56de\u590d"],
  executing_ops: ["Running tools", "\u6b63\u5728\u6267\u884c\u5de5\u5177"], done: ["Done", "\u5df2\u5b8c\u6210"],
  batch_rejected: ["Batch rejected", "\u6279\u91cf\u64cd\u4f5c\u88ab\u62d2\u7edd"], running_provider: ["Calling provider", "\u6b63\u5728\u8c03\u7528\u6a21\u578b\u670d\u52a1"],
  queued: ["Queued", "\u6392\u961f\u4e2d"], running: ["Running", "\u8fd0\u884c\u4e2d"], completed: ["Completed", "\u5df2\u5b8c\u6210"],
  failed: ["Failed", "\u5931\u8d25"], canceled: ["Canceled", "\u5df2\u53d6\u6d88"],
  synced: ["Synced", "\u5df2\u540c\u6b65"], recovered: ["Recovered", "\u5df2\u6062\u590d"],
  local_only: ["Local only", "\u4ec5\u672c\u5730"], drift_detected: ["Out of sync", "\u4e0d\u540c\u6b65"],
  global: ["Global", "\u5168\u5c40"], project: ["Project", "\u9879\u76ee"],
  low: ["Low", "\u4f4e"], medium: ["Medium", "\u4e2d"], high: ["High", "\u9ad8"],
  auto: ["Auto", "\u81ea\u52a8"], ask: ["Ask", "\u8be2\u95ee"], "read-only": ["Read-only", "\u53ea\u8bfb"],
};

export function displayLabel(lang: Lang, value: string): string {
  return Object.hasOwn(labels, value) ? tr(lang, ...labels[value]) : value;
}

export function errorNotice(lang: Lang, error: { code?: string; status?: number; message: string }): string {
  const message = error?.message || String(error);
  if (lang === "en" || !error) return message;
  const detail = error.code && !message.includes(error.code) ? `${error.code}: ${message}` : message;
  let hint = "\u64cd\u4f5c\u5931\u8d25";
  if (error.status === 401 || error.status === 403) hint = "\u8bbf\u95ee\u88ab\u62d2\u7edd\uff0c\u8bf7\u68c0\u67e5\u6743\u9650";
  else if (error.code === "INVALID_ARGS") hint = "\u8bf7\u68c0\u67e5\u8f93\u5165\u53c2\u6570";
  else if (error.code === "ARCHIVE_RESTORE_CONFLICT") hint = "\u5df2\u6709\u4f1a\u8bdd\u8bb0\u5f55\uff0c\u8bf7\u5148\u5f52\u6863\u518d\u6062\u590d";
  else if (error.code === "UPLOAD_DUPLICATE") hint = "\u9644\u4ef6\u91cd\u540d\uff0c\u8bf7\u4fee\u6539\u6587\u4ef6\u540d";
  else if (error.code === "EXT_NOT_CONNECTED") hint = "\u8bf7\u5728\u6865\u63a5\u9875\u68c0\u67e5 Chrome \u6269\u5c55\u8fde\u63a5";
  else if (error.code === "SERVICE_OFFLINE" || error.message === "Failed to fetch") hint = "\u65e0\u6cd5\u8fde\u63a5\u672c\u5730\u670d\u52a1\uff0c\u8bf7\u8fd0\u884c wla status";
  else if (error.code === "SUBMIT_UNKNOWN") hint = "\u63d0\u4ea4\u7ed3\u679c\u672a\u77e5\uff0c\u8bf7\u6838\u5bf9\u539f\u56de\u6267\uff0c\u4e0d\u8981\u91cd\u53d1";
  return `${hint}\uff1a${detail}`;
}

export function releaseLabel(version?: string): string {
  return version ? `V${version.replace(/\.0$/, "")}` : "—";
}
