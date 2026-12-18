// A duration of whole seconds as the eval pages and refusal copy word it. Shared by the create
// form, the eval detail page and the extend refusal text (lib/evalReasons.ts), which sits below the
// pages and so cannot import it from one.

/**
 * A duration in seconds as exact hours, minutes and seconds ("1 hour 30 minutes"), with zero parts
 * omitted and no rounding.
 */
export function formatDuration(totalSeconds: number): string {
  const h = Math.floor(totalSeconds / 3600);
  const m = Math.floor((totalSeconds % 3600) / 60);
  const s = totalSeconds % 60;
  const part = (n: number, unit: string) => (n === 0 ? [] : [`${n} ${unit}${n === 1 ? "" : "s"}`]);
  const parts = [...part(h, "hour"), ...part(m, "minute"), ...part(s, "second")];
  return parts.length > 0 ? parts.join(" ") : "0 seconds";
}
