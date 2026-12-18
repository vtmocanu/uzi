// @vitest-environment jsdom
import { afterEach, describe, it, expect, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { ScopePicker } from "./ScopePicker";

afterEach(() => {
  cleanup();
});

describe("ScopePicker option copy (#5190)", () => {
  it("tells an admin that the admin scope also writes their own resources", () => {
    render(<ScopePicker admin value="user" onChange={vi.fn()} />);
    expect(
      screen.getByRole("option", { name: "Admin (your own reads and writes, plus read-only admin views)" }),
    ).toBeTruthy();
    expect(screen.getByRole("option", { name: "User — your own access" })).toBeTruthy();
  });
});
