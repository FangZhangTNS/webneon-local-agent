function pad2(n: number): string {
  return String(n).padStart(2, "0");
}

function parseTimestamp(raw?: string): Date | null {
  if (!raw || typeof raw !== "string") return null;
  const d = new Date(raw);
  return Number.isNaN(d.getTime()) ? null : d;
}

/** Formats an ISO/RFC3339 timestamp in the OS local timezone as HH:MM:SS. */
export function formatLocalTime(raw?: string): string {
  const d = parseTimestamp(raw);
  if (!d) return raw ? raw.slice(11, 19) : "";
  return `${pad2(d.getHours())}:${pad2(d.getMinutes())}:${pad2(d.getSeconds())}`;
}

/** Formats an ISO/RFC3339 timestamp in the OS local timezone as YYYY-MM-DD HH:MM[:SS]. */
export function formatLocalDateTime(raw?: string, includeSeconds = false): string {
  const d = parseTimestamp(raw);
  if (!d) return raw ? raw.slice(0, 16) : "";
  const base = `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
  return includeSeconds ? `${base}:${pad2(d.getSeconds())}` : base;
}

/** Formats a Date (defaults to now) in the OS local timezone as YYYY-MM-DD. */
export function formatLocalDate(d: Date = new Date()): string {
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())}`;
}
