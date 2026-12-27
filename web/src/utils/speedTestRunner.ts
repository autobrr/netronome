/*
 * Copyright (c) 2024-2026, s0up and the autobrr contributors.
 * SPDX-License-Identifier: GPL-2.0-or-later
 */

import type { SpeedTestOptions, SpeedTestOutcome, SpeedTestUpdate } from "../types/speedtest.ts";
import type { TestProgress } from "../types/types.ts";

const pollIntervalMs = 2000;

interface SpeedTestApi {
  runSpeedTest(options: SpeedTestOptions, runId: string): Promise<SpeedTestOutcome>;
  getSpeedTestStatus(runId: string): Promise<SpeedTestUpdate>;
}

interface SpeedTestRun {
  readonly id: string;
  readonly progress: TestProgress | null;
}

type ProgressUpdate = Pick<SpeedTestUpdate, "type"> & Partial<SpeedTestUpdate>;

const toProgress = (update: ProgressUpdate, options: SpeedTestOptions): TestProgress | null => {
  const isIperf = options.useIperf ?? false;
  const isLibrespeed = options.useLibrespeed ?? false;
  const isReset = update.type === "";
  if (update.isComplete || (isReset && !isIperf && !isLibrespeed)) return null;
  return {
    currentServer: update.serverName ?? "",
    currentTest: update.type,
    currentSpeed: update.speed ?? 0,
    isComplete: false,
    type: update.type,
    speed: update.speed ?? 0,
    latency: parseFloat(update.latency ?? "") || 0,
    isScheduled: false,
    progress: update.progress ?? 0,
    isIperf,
    isLibrespeed,
  };
};

const initialProgress = (options: SpeedTestOptions) => {
  if (options.useIperf) return toProgress({ type: "download", serverName: options.serverName }, options);
  if (options.useLibrespeed) return toProgress({ type: "running" }, options);
  return null;
};

const createRunId = () =>
  Array.from(crypto.getRandomValues(new Uint8Array(16)), (byte) => byte.toString(16).padStart(2, "0")).join("");

/**
 * Runs one speed test at a time and follows its progress. Only the response to the test request ends a run:
 * `start` resolves after a successful test and rejects after a failed one.
 */
export const createSpeedTestRunner = (api: SpeedTestApi) => {
  let run: SpeedTestRun | null = null;
  const listeners = new Set<() => void>();
  const publish = (next: SpeedTestRun | null) => {
    run = next;
    listeners.forEach((listener) => listener());
  };

  return {
    subscribe: (listener: () => void) => {
      listeners.add(listener);
      return () => {
        listeners.delete(listener);
      };
    },
    getRun: () => run,
    start: async (options: SpeedTestOptions): Promise<SpeedTestOutcome> => {
      if (run) throw new Error("A speed test is already running");
      const id = createRunId();
      let lastPoll = 0;
      let lastAppliedPoll = 0;
      const poll = async () => {
        const thisPoll = ++lastPoll;
        try {
          const update = await api.getSpeedTestStatus(id);
          if (run?.id !== id || update.runId !== id || thisPoll < lastAppliedPoll) return;
          lastAppliedPoll = thisPoll;
          publish({ id, progress: toProgress(update, options) });
        } catch (error) {
          console.error("Test status check error:", error);
        }
      };

      publish({ id, progress: initialProgress(options) });
      const pollTimer = setInterval(poll, pollIntervalMs);
      try {
        return await api.runSpeedTest(options, id);
      } finally {
        clearInterval(pollTimer);
        publish(null);
      }
    },
  };
};

/** Lists the speeds that a finished test measured, or returns undefined after a ping-only test. */
export const describeSpeeds = (options: SpeedTestOptions, outcome: SpeedTestOutcome) => {
  const speeds = [
    options.enableDownload && `Download: ${outcome.downloadSpeed.toFixed(2)} Mbps`,
    options.enableUpload && `Upload: ${outcome.uploadSpeed.toFixed(2)} Mbps`,
  ].filter(Boolean);
  return speeds.length > 0 ? speeds.join(", ") : undefined;
};
