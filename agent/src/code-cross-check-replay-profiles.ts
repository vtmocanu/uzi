/** Explicit executing-brief pins, separate from the byte-frozen corpus. */
export type ReplayProfile = "baseline" | "revised";
export const REPLAY_PROFILES = {
  baseline: {
    codex: "29e410c44476fb6e2560fd03c2d990de24cee2193e6df6c250085cb1b39252a5",
    claude: "27f677678fbf3ffb78c08ec6d5549ca4ceaf722b6997e8599a5fe03092413192",
  },
  revised: {
    codex: "9d8f80c385e8714666017d614b05fcad92efb43e73c865c70af4e0a407e46e85",
    claude: "10e427ea79f4e521b739e603193156857a0f62f5de0f7445c8d6718f77108403",
  },
} as const;
