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

interface OutcomeHandlers {
  onSaved(): void;
  onSuccess(outcome: SpeedTestOutcome): void;
  onFailure(error: unknown): void;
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
 * Runs one speed test at a time and follows its progress. Only the response to the test request ends a run and
 * calls an outcome handler. Without a subscriber, for example after a sign-out, it does not poll, and it calls only
 * onSaved, which tells that a successful test added a result.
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
    start: async (options: SpeedTestOptions, { onSaved, onSuccess, onFailure }: OutcomeHandlers) => {
      if (run) throw new Error("A speed test is already running");
      const id = createRunId();
      let shownRevision = 0;
      const poll = async () => {
        if (listeners.size === 0) return;
        try {
          const update = await api.getSpeedTestStatus(id);
          const revision = update.revision ?? 0;
          if (run?.id !== id || update.runId !== id || revision < shownRevision) return;
          shownRevision = revision;
          publish({ id, progress: toProgress(update, options) });
        } catch (error) {
          console.error("Test status check error:", error);
        }
      };

      publish({ id, progress: initialProgress(options) });
      const pollTimer = setInterval(poll, pollIntervalMs);
      const end = (announce: () => void) => {
        clearInterval(pollTimer);
        publish(null);
        if (listeners.size > 0) announce();
      };
      await api.runSpeedTest(options, id).then(
        (outcome) => {
          onSaved();
          end(() => onSuccess(outcome));
        },
        (error: unknown) => end(() => onFailure(error)),
      );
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
