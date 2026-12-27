/*
 * Copyright (c) 2024-2026, s0up and the autobrr contributors.
 * SPDX-License-Identifier: GPL-2.0-or-later
 */

import { strict as assert } from "node:assert";
import { test } from "node:test";
import {
  apiNavigateFallbackDenylist,
  exportNetworkOnlyRoute,
  speedtestServersNetworkOnlyRoute,
  speedtestStatusNetworkOnlyRoute,
} from "./pwaRuntimeCaching.ts";

test("server catalogue requests bypass PWA runtime caches", () => {
  assert.equal(speedtestServersNetworkOnlyRoute.handler, "NetworkOnly");
  assert.match(
    "https://netronome.example/api/servers?testType=speedtest&refresh=true",
    speedtestServersNetworkOnlyRoute.urlPattern,
  );
  assert.match(
    "https://netronome.example/api/servers/catalogue/status?global=true",
    speedtestServersNetworkOnlyRoute.urlPattern,
  );
  assert.doesNotMatch(
    "https://netronome.example/api/server-status",
    speedtestServersNetworkOnlyRoute.urlPattern,
  );
});

test("speed test status bypasses PWA runtime caches", () => {
  assert.equal(speedtestStatusNetworkOnlyRoute.handler, "NetworkOnly");
  assert.match(
    "https://netronome.example/netronome/api/speedtest/status?runId=1",
    speedtestStatusNetworkOnlyRoute.urlPattern,
  );
  assert.doesNotMatch(
    "https://netronome.example/api/speedtest/history?timeRange=1w",
    speedtestStatusNetworkOnlyRoute.urlPattern,
  );
});

test("export downloads bypass the PWA caches and the app shell", () => {
  const url = "https://netronome.example/netronome/api/export/dns?format=csv";
  assert.equal(exportNetworkOnlyRoute.handler, "NetworkOnly");
  assert.match(url, exportNetworkOnlyRoute.urlPattern);
  assert.ok(apiNavigateFallbackDenylist.some((pattern) => pattern.test(new URL(url).pathname)));
  assert.ok(!apiNavigateFallbackDenylist.some((pattern) => pattern.test("/netronome/settings")));
});
