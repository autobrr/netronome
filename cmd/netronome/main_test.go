// Copyright (c) 2024-2026, s0up and the autobrr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/autobrr/netronome/internal/config"
	"github.com/autobrr/netronome/internal/database"
)

// A config file that does not decode must stop the agent. It must not start on
// defaults, because the defaults have no API key.
func TestRunAgentFailsOnBadConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(path, []byte("[agent\n"), 0o600))

	setConfigPath(t, path)

	require.ErrorContains(t, runAgent(agentCmd, nil), "failed to load configuration")
}

func setConfigPath(t *testing.T, path string) {
	t.Helper()

	old := configPath
	configPath = path
	t.Cleanup(func() { configPath = old })
}

func setStdin(t *testing.T, input string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "stdin")
	require.NoError(t, os.WriteFile(path, []byte(input), 0o600))
	f, err := os.Open(path)
	require.NoError(t, err)

	old := os.Stdin
	os.Stdin = f
	t.Cleanup(func() {
		os.Stdin = old
		require.NoError(t, f.Close())
	})
}

// Without a config file, serve keeps its database in the working directory.
// The account commands must use that database. A config file that a command
// writes moves the database of the server to the directory of that file.
func TestAccountCommandsUseServerDatabaseWithoutConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("AppData", dir)
	t.Setenv("NETRONOME__DB_TYPE", "")
	t.Setenv("NETRONOME__DB_PATH", "")
	t.Chdir(dir)
	setConfigPath(t, "")

	setStdin(t, "first-password\n")
	require.NoError(t, createUser(createUserCmd, []string{"admin"}))
	setStdin(t, "second-password\n")
	require.NoError(t, changePassword(changePasswordCmd, []string{"admin"}))

	for _, path := range config.DefaultConfigPaths() {
		require.NoFileExists(t, path)
	}

	cfg, err := config.Load("")
	require.NoError(t, err)
	db := database.New(cfg.Database)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	user, err := db.GetUserByUsername(t.Context(), "admin")
	require.NoError(t, err)
	require.True(t, db.ValidatePassword(user, "second-password"))
}

func TestAccountCommandsDoNotWriteMissingConfig(t *testing.T) {
	commands := map[string]func() error{
		"create-user":     func() error { return createUser(createUserCmd, []string{"admin"}) },
		"change-password": func() error { return changePassword(changePasswordCmd, []string{"admin"}) },
	}

	for name, run := range commands {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			setConfigPath(t, path)

			require.ErrorContains(t, run(), "failed to load configuration")
			require.NoFileExists(t, path)
		})
	}
}
