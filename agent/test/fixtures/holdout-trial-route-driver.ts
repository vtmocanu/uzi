import assert from "node:assert/strict";
import { runMountedHoldoutFixture } from "./holdout-route-driver.js";

const expectation = process.env.UZI_HOLDOUT_FIXTURE_EXPECTATION;
assert(expectation === "passed" || expectation === "overlay_conflict");
assert.equal(process.env.UZI_HOLDOUT_FIXTURE_BASE_TREE, undefined);
await runMountedHoldoutFixture(process.argv.slice(2), expectation);
