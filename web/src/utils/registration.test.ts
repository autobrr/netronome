/*
 * Copyright (c) 2024-2026, s0up and the autobrr contributors.
 * SPDX-License-Identifier: GPL-2.0-or-later
 */

import { strict as assert } from "node:assert";
import { test } from "node:test";
import { canRegister } from "./registration.ts";

const cases = [
  { name: "no user and no OIDC", hasUsers: false, oidcConfigured: false, want: true },
  { name: "no user and OIDC configured", hasUsers: false, oidcConfigured: true, want: false },
  { name: "a user and no OIDC", hasUsers: true, oidcConfigured: false, want: false },
  { name: "a user and OIDC configured", hasUsers: true, oidcConfigured: true, want: false },
];

for (const { name, want, ...status } of cases) {
  test(`canRegister with ${name}`, () => {
    assert.equal(canRegister(status), want);
  });
}
