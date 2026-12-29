import "../index.css";
import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { PipelineBadge } from "./PipelineBadge";

afterEach(cleanup);

// The computed badge text color and dot animation, which jsdom cannot resolve from Tailwind
// classes. A non-https web_url renders the plain pill, whose first child is the Badge.
function treatment(label: string) {
  const badge = screen.getByLabelText(`CI ${label}`).firstElementChild!;
  const dot = badge.querySelector('[aria-hidden="true"]')!;
  return {
    color: getComputedStyle(badge).color,
    animation: getComputedStyle(dot).animationName,
  };
}

// #5330: GitLab's unfinished `waiting_for_callback` and `canceling` render like `running`.
describe("PipelineBadge running treatment", () => {
  it.each([
    ["waiting_for_callback", "waiting for callback"],
    ["canceling", "canceling"],
  ])("renders %s like running", (status, label) => {
    render(
      <>
        {[status, "running", "unknown"].map((s) => (
          <PipelineBadge
            key={s}
            pipeline={{
              ref: "main",
              status: s,
              web_url: "",
              pipeline_id: 1,
              synced_at: "2026-07-06T12:00:00Z",
            }}
          />
        ))}
      </>,
    );
    const running = treatment("running");
    const neutral = treatment("unknown");
    // Control: the stylesheet is loaded and the two tones are distinguishable.
    expect(running.color, `neutral control is ${neutral.color}`).not.toBe(neutral.color);

    const got = treatment(label);
    expect(got.color, `neutral control is ${neutral.color}`).toBe(running.color);
    expect(got.animation).toBe(running.animation);
    expect(got.animation).not.toBe("none");
  });
});
