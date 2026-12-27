/*
 * Copyright (c) 2024-2026, s0up and the autobrr contributors.
 * SPDX-License-Identifier: GPL-2.0-or-later
 */

import { strict as assert } from "node:assert";
import { test, type TestContext } from "node:test";
import { createSpeedTestRunner, describeSpeeds } from "./speedTestRunner.ts";
import type { SpeedTestOptions, SpeedTestOutcome, SpeedTestUpdate } from "../types/speedtest.ts";

const fullTest: SpeedTestOptions = { serverIds: ["1"], enableDownload: true, enableUpload: true };
const outcome: SpeedTestOutcome = { downloadSpeed: 100, uploadSpeed: 50 };
const settled = () => new Promise((resolve) => setImmediate(resolve));

let revision = 0;
const update = (runId: string | undefined, type: string, changes: Partial<SpeedTestUpdate> = {}): SpeedTestUpdate => ({
  runId,
  revision: ++revision,
  type,
  serverName: "Hostinger",
  speed: 10,
  progress: 50,
  isComplete: false,
  ...changes,
});

const deferred = <T>() => {
  let resolve!: (value: T) => void;
  let reject!: (reason: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
};

const startHarness = (t: TestContext) => {
  t.mock.timers.enable({ apis: ["setInterval"] });
  const requests: { runId: string; request: ReturnType<typeof deferred<SpeedTestOutcome>> }[] = [];
  const polls: { runId: string; response: ReturnType<typeof deferred<SpeedTestUpdate>> }[] = [];
  const runner = createSpeedTestRunner({
    runSpeedTest: (_options, runId) => {
      const request = deferred<SpeedTestOutcome>();
      requests.push({ runId, request });
      return request.promise;
    },
    getSpeedTestStatus: (runId) => {
      const response = deferred<SpeedTestUpdate>();
      polls.push({ runId, response });
      return response.promise;
    },
  });
  const announced: string[] = [];
  let refreshes = 0;
  const handlers = {
    onSaved: () => refreshes++,
    onSuccess: () => announced.push("completed"),
    onFailure: (error: unknown) => announced.push((error as Error).message),
  };
  const unsubscribe = runner.subscribe(() => {});
  return {
    runner,
    handlers,
    unsubscribe,
    polls,
    announced,
    refreshes: () => refreshes,
    start: (options = fullTest) => {
      const ended = runner.start(options, handlers);
      return { ...requests[requests.length - 1], ended };
    },
    poll: () => {
      t.mock.timers.tick(2000);
      return polls[polls.length - 1].response;
    },
    phase: () => runner.getRun()?.progress?.type,
  };
};

test("a run shows only its own progress", async (t) => {
  const { runner, start, poll, polls, phase } = startHarness(t);
  const { runId, request, ended } = start();
  poll().resolve(update(runId, "download"));
  await settled();
  assert.equal(polls[0].runId, runId);
  assert.equal(phase(), "download");
  const shown = runner.getRun()?.progress;

  for (const foreign of [
    update("scheduled", "upload", { serverName: "Orange", progress: 100 }),
    update("scheduled", "complete", { isComplete: true }),
    update("scheduled", ""),
    update(undefined, "upload", { isComplete: true }),
    update(undefined, ""),
  ]) {
    poll().resolve(foreign);
    await settled();
    assert.equal(runner.getRun()?.progress, shown);
  }
  request.resolve(outcome);
  await ended;
});

test("a reset clears the phase without ending the run", async (t) => {
  const { runner, start, poll, phase, announced } = startHarness(t);
  const { runId, request, ended } = start();
  poll().resolve(update(runId, "upload", { progress: 100 }));
  await settled();
  poll().resolve(update(runId, "", { serverName: "", speed: 0, progress: 0 }));
  await settled();
  assert.equal(runner.getRun()?.id, runId);
  assert.equal(runner.getRun()?.progress, null);
  assert.deepEqual(announced, []);

  poll().resolve(update(runId, "ping"));
  await settled();
  assert.equal(phase(), "ping");
  request.resolve(outcome);
  await ended;
});

test("an upload at 100% can still fail", async (t) => {
  const { runner, start, poll, phase, announced } = startHarness(t);
  const { runId, request, ended } = start();
  poll().resolve(update(runId, "upload", { progress: 100 }));
  await settled();
  assert.equal(phase(), "upload");
  assert.deepEqual(announced, []);

  request.reject(new Error("upload failed"));
  await ended;
  assert.deepEqual(announced, ["upload failed"]);
  assert.equal(runner.getRun(), null);
});

test("only the test request completes a run", async (t) => {
  const { runner, start, poll, announced } = startHarness(t);
  const { runId, request, ended } = start({ serverIds: ["1"] });
  poll().resolve(update(runId, "complete", { progress: 100, isComplete: true }));
  await settled();
  assert.deepEqual(announced, []);
  assert.equal(runner.getRun()?.id, runId);
  assert.equal(runner.getRun()?.progress, null);

  request.resolve(outcome);
  await ended;
  assert.deepEqual(announced, ["completed"]);
  assert.equal(runner.getRun(), null);
});

test("a late poll cannot restore cleared progress", async (t) => {
  const { runner, start, poll, phase, announced } = startHarness(t);
  const first = start();
  const upload = update(first.runId, "upload");
  const reset = update(first.runId, "");
  const [earlyPoll, latePoll] = [poll(), poll()];
  earlyPoll.resolve(reset);
  await settled();
  latePoll.resolve(upload);
  await settled();
  assert.equal(phase(), undefined);

  const [slowPoll, fastPoll] = [poll(), poll()];
  fastPoll.resolve(reset);
  await settled();
  slowPoll.resolve(upload);
  await settled();
  assert.equal(phase(), undefined);

  const beforeEnd = poll();
  first.request.reject(new Error("cancelled"));
  await first.ended;
  beforeEnd.resolve(update(first.runId, "upload"));
  await settled();
  assert.equal(runner.getRun(), null);

  const duringFirst = update(first.runId, "complete", { isComplete: true });
  const second = start();
  assert.notEqual(second.runId, first.runId);
  poll().resolve(update(second.runId, "download"));
  await settled();
  poll().resolve(duringFirst);
  await settled();
  assert.equal(phase(), "download");
  assert.deepEqual(announced, ["cancelled"]);
  second.request.resolve(outcome);
  await second.ended;
});

test("a second test cannot start before the first response", async (t) => {
  const { runner, start, polls, announced, handlers } = startHarness(t);
  const { runId, request, ended } = start({ serverIds: ["1"], enableDownload: true });
  await assert.rejects(runner.start(fullTest, handlers), /already running/);
  assert.equal(runner.getRun()?.id, runId);
  request.resolve(outcome);
  await ended;
  assert.deepEqual(announced, ["completed"]);

  t.mock.timers.tick(60_000);
  assert.equal(polls.length, 0);
});

for (const [response, expectedRefreshes, settle] of [
  ["success", 1, (request: ReturnType<typeof deferred<SpeedTestOutcome>>) => request.resolve(outcome)],
  ["failure", 0, (request: ReturnType<typeof deferred<SpeedTestOutcome>>) => request.reject(new Error("cancelled"))],
] as const) {
  test(`a closed page does not poll or announce a late ${response}, but refreshes the saved results`, async (t) => {
    const { runner, start, polls, announced, refreshes, unsubscribe } = startHarness(t);
    const { request, ended } = start();
    t.mock.timers.tick(2000);
    assert.equal(polls.length, 1);
    unsubscribe();
    t.mock.timers.tick(10_000);
    assert.equal(polls.length, 1);
    assert.equal(refreshes(), 0);
    settle(request);
    await ended;
    assert.deepEqual(announced, []);
    assert.equal(refreshes(), expectedRefreshes);
    assert.equal(runner.getRun(), null);
  });
}

test("a page that subscribes again keeps following its run", async (t) => {
  const { runner, start, poll, phase, announced, unsubscribe } = startHarness(t);
  const { runId, request, ended } = start();
  unsubscribe();
  runner.subscribe(() => {});
  poll().resolve(update(runId, "download"));
  await settled();
  assert.equal(phase(), "download");
  request.resolve(outcome);
  await ended;
  assert.deepEqual(announced, ["completed"]);
});

test("a failed poll keeps the shown progress", async (t) => {
  t.mock.method(console, "error", () => {});
  const { start, poll, phase } = startHarness(t);
  const { runId, request, ended } = start();
  poll().resolve(update(runId, "download"));
  await settled();
  poll().reject(new Error("offline"));
  await settled();
  assert.equal(phase(), "download");
  request.resolve(outcome);
  await ended;
});

test("iperf3 and LibreSpeed keep their provider without an active phase", async (t) => {
  const { runner, start, poll } = startHarness(t);
  for (const [options, initialType] of [
    [{ ...fullTest, useIperf: true, serverName: "Lab" }, "download"],
    [{ ...fullTest, useLibrespeed: true }, "running"],
  ] as const) {
    const { runId, request, ended } = start(options);
    const provider = { isIperf: "useIperf" in options, isLibrespeed: "useLibrespeed" in options };
    assert.partialDeepStrictEqual(runner.getRun()?.progress, { type: initialType, ...provider });
    poll().resolve(update(runId, "", { speed: 0, progress: 0 }));
    await settled();
    assert.partialDeepStrictEqual(runner.getRun()?.progress, { type: "", progress: 0, ...provider });
    request.resolve(outcome);
    await ended;
  }
});

test("subscribers hear each change until they leave", async (t) => {
  const { runner, start } = startHarness(t);
  let changes = 0;
  const unsubscribe = runner.subscribe(() => changes++);
  const { request, ended } = start();
  request.resolve(outcome);
  await ended;
  assert.equal(changes, 2);
  unsubscribe();
  const next = start();
  next.request.resolve(outcome);
  await next.ended;
  assert.equal(changes, 2);
});

test("the outcome lists only the measured directions", () => {
  assert.equal(describeSpeeds(fullTest, outcome), "Download: 100.00 Mbps, Upload: 50.00 Mbps");
  assert.equal(describeSpeeds({ serverIds: [], enableDownload: true }, outcome), "Download: 100.00 Mbps");
  assert.equal(describeSpeeds({ serverIds: [], enableUpload: true }, outcome), "Upload: 50.00 Mbps");
  assert.equal(describeSpeeds({ serverIds: [] }, outcome), undefined);
});
