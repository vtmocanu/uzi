// The schedule targets that can choose an execution provider.
export function supportsScheduleProvider(target: string): boolean {
  return target === "issue" || target === "sweep";
}
