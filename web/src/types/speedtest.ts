/*
 * Copyright (c) 2024-2026, s0up and the autobrr contributors.
 * SPDX-License-Identifier: GPL-2.0-or-later
 */

export interface SpeedTestOptions {
  serverIds: string[];
  enableDownload?: boolean;
  enableUpload?: boolean;
  useIperf?: boolean;
  useLibrespeed?: boolean;
  serverHost?: string;
  serverName?: string;
  isPublicServer?: boolean;
}

/** The latest progress of one speed test run. An empty type means that no phase is active. */
export interface SpeedTestUpdate {
  runId?: string;
  /** Increases with each update of a run. */
  revision?: number;
  type: string;
  serverName: string;
  speed: number;
  progress: number;
  isComplete: boolean;
  latency?: string;
}

/** The speeds in the response to a successful speed test. */
export interface SpeedTestOutcome {
  downloadSpeed: number;
  uploadSpeed: number;
}
