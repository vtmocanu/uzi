import type { StartPreviewProvider } from "./apiTypes";
import { stripDisplayCell } from "./safeText";

function caption(provider: StartPreviewProvider): string {
  const name = stripDisplayCell(provider.name).replace(/\s+/gu, " ").trim() ||
    stripDisplayCell(provider.id).trim() || "Named provider";
  return `${name} · ${provider.engine === "codex" ? "Codex" : "Claude"}`;
}

export function providerOptionLabel(provider: StartPreviewProvider, roster: StartPreviewProvider[]): string {
  const label = caption(provider);
  const duplicate = roster.some((other) => other.id !== provider.id && caption(other) === label);
  return duplicate ? `${label} · ${stripDisplayCell(provider.id)}` : label;
}
