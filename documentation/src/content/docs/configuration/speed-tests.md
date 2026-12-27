---
title: Speed tests
description: Configure the Speedtest.net, iperf3, and LibreSpeed tests, their time limits, and their connections.
sidebar:
  order: 4
---

Netronome runs speed tests with three providers:

- Speedtest.net, built into Netronome.
- iperf3, against an iperf3 server that you add. This needs the `iperf3` program on the host that runs Netronome.
- LibreSpeed, against public or custom LibreSpeed servers. This needs the `librespeed-cli` program on the host that runs Netronome.

You select the provider and the server in the web interface. The keys on this page go in `config.toml` or in environment variables.

## Speedtest.net

Netronome limits Speedtest.net tests to 5 minutes. This limit applies to tests that you start in the web interface or through the application programming interface (API).

If the caller sets an earlier deadline, Netronome uses that deadline. The limit applies until Netronome makes its [final decision to save the result](#saving-results).

Netronome allows up to 30 seconds to find a server and up to 30 seconds for the ping test.

- `speedtest.timeout` (default `30`): This value sets the time limit in seconds. Netronome applies the limit separately to the download test and the upload test. With the default limit, the full test can take longer than 30 seconds.

  Each test measures the data transfer for up to 15 seconds.

  Before Netronome measures the upload speed, it sends test requests to select the upload size. The upload time limit includes the time for these requests. On a connection with low speed or high latency, they can take about 8 seconds.

  If you set the limit below 25 seconds, the test can fail even when the connection works correctly.

- `speedtest.connections` (default `0`): This value sets the maximum number of parallel connections for the download test and the upload test.

Each key also has an environment variable. See [Environment variables](/reference/environment-variables/).

With `connections = 0`, the test library chooses:

- Download: one connection for each CPU core.
- Upload: one connection for each CPU core, with a maximum of 8.

A higher value, for example `32`, can give more accurate results on links faster than 1 Gbit/s.

```toml title="config.toml"
[speedtest]
timeout = 30
connections = 32
```

Netronome adjusts the size of each upload request to the upload speed and the number of connections.

### Servers

The server list shows the Speedtest.net servers, nearest first. Netronome keeps the list in its database. A refresh adds new servers and updates the known servers. It does not remove servers.

If you select a speed test server, Netronome uses only that server.

If you do not select a server, Netronome sends a short ping to each server in the list. An HTTP error response does not count as an answer. In a schedule, "Closest server (auto)" tells Netronome to select the server.

On each attempt, Netronome applies the [rules for recent failures](#server-selection-after-a-failure). From the available servers, Netronome finds the nearest server that answers. It compares that server with the others that answer and are at most 5 kilometers farther away. Netronome selects the server with the lowest latency in this group.

If no available server answers, Netronome tries the nearest available server.

To use a server that is not in the list, type its ID in the Server ID field and add it. Netronome then asks Speedtest.net for the server with that ID.

Some servers redirect HTTP requests to HTTPS. Before the test starts, Netronome follows redirects to find the initial address for the test.

Netronome uses one Speedtest.net server ID per attempt. The server can redirect individual requests to other addresses. Netronome saves the result under the selected ID.

### Server selection after a failure

After a Speedtest.net server fails a test, automatic selection skips it for 24 hours. Each new failure restarts the 24 hours. If the second attempt succeeds, the first failure still counts.

Netronome shares the failure record across all schedules and manual tests on the same instance. If you select the server yourself, Netronome always uses it. A failure on that server also counts.

To use the server again sooner, open Server Selection on the Speed Test tab. Select the server. Click Run to test both download and upload.

If the ping test and both transfers succeed, Netronome can select the server again immediately. A successful test that omits either transfer does not end the 24 hours.

Netronome counts these failures:

- The ping test fails.
- The server refuses the connection or the connection breaks.
- The download or upload transfers no data or produces an invalid speed.
- The ping test, the download test, or the upload test reaches its own time limit.

These events do not start the 24 hours:

- The server does not answer the short ping before selection.
- The search for servers fails.
- The caller cancels the test.
- The full speed test reaches its time limit.

If every remaining server failed in the last 24 hours, Netronome tries the server whose last failure was the earliest.

In the log, find "Automatic speed tests avoid this server after a failure". The entry shows the server name and ID. The `excluded_until` field shows when the 24 hours end.

Netronome keeps the failures in memory. After a restart, Netronome can select any server again. The server list stays the same.

### Failed tests

For Speedtest.net, the ping test and each download or upload test that you enable must succeed.

If Netronome selects the server automatically and one of these tests fails, Netronome repeats the full speed test once on a different server. If a part of the test reaches its time limit, Netronome counts that part as a failure.

Netronome uses the same [selection rule](#servers) for the remaining servers in the list. If the list has no other server, the speed test fails.

If Netronome transfers data with two servers, the speed test can use more data.

Both attempts share the [time limit for the full speed test](#speedtestnet). Netronome restarts the download and upload time limits for the second server. If the full speed test reaches its time limit at or before the [final decision](#saving-results), the speed test fails.

If the second attempt succeeds, Netronome saves only the result from the second server. Netronome sends the configured notifications for that result and skips Speed Test Failed. The log names the first server and shows which part of the test failed and why.

Netronome excludes HTTP error responses from the data transfer and latency measurements.

If the speed test fails, Netronome saves no result for that test. The history and the charts omit the failed test. Each chart draws a line between the results before and after the failed test. Earlier results stay in the history.

A low speed, for example 0.1 Mbit/s, does not cause a second attempt. Netronome can still save the result.

Netronome sends one Speed Test Failed event for each failed test. To get an alert, [add a rule](/configuration/notifications/) for this event.

### Saving results

A commit makes the result permanent in the database. Immediately before the commit, Netronome makes its final decision to save the result.

Netronome makes sure that the caller did not cancel the test and that no time limit expired. If Netronome detects a cancellation at or before this decision, it saves no result and sends no notification.

After Netronome decides to save the result, it requests the commit and waits for the database to reply. If the client closes the request at this point, Netronome cannot cancel the commit. If PostgreSQL stops responding, the request can stay open indefinitely, even after 5 minutes.

If the database reports that the commit succeeded, Netronome sends any configured notifications. If the connection breaks before Netronome receives the reply, the database can still save the result. Before you repeat the test, make sure that the test history contains no result for that test.

The client request can end for these reasons:

- You close or reload the browser page.
- The API client stops waiting for a response.
- The reverse proxy reaches its read timeout.

By default, nginx waits up to 60 seconds between reads from Netronome. The [nginx example](/configuration/reverse-proxy/#serve-netronome-under-a-subpath) sets a longer `proxy_read_timeout`.

## iperf3

Add an iperf3 server in the web interface with a name, a host, and a port (5201 is the iperf3 default). Before each iperf3 test, Netronome runs `ping` against the server to measure the latency.

- `speedtest.iperf.test_duration` (default `10`): The length of the iperf3 test, in seconds.
- `speedtest.iperf.parallel_conns` (default `4`): The number of parallel TCP connections.
- `speedtest.iperf.timeout` (default `60`): The time limit for the `iperf3` program, in seconds.
- `speedtest.iperf.ping.count` (default `5`): The number of ping packets.
- `speedtest.iperf.ping.interval` (default `1000`): The time between ping packets, in milliseconds.
- `speedtest.iperf.ping.timeout` (default `10`): The time limit for the ping step, in seconds.

If the ping step fails, the iperf3 test continues without a latency value.

```toml title="config.toml"
[speedtest.iperf]
test_duration = 10
parallel_conns = 4
timeout = 60

[speedtest.iperf.ping]
count = 5
interval = 1000
timeout = 10
```

:::note
If you start an iperf3 test in the web interface, Netronome applies `speedtest.timeout` to the full test. If you increase `test_duration`, increase `speedtest.timeout` too.
:::

## LibreSpeed

- `speedtest.librespeed.timeout` (default `60`): The time limit in seconds for a LibreSpeed test that you start in the web interface. If the value in `config.toml` is `0`, Netronome uses 60.

The server list contains two groups:

- Public servers from `librespeed.org`. Netronome keeps this list for 30 minutes.
- Custom servers from the file `librespeed-servers.json`, in the same directory as `config.toml`. If the file does not exist, the list has no custom servers.

The custom file is a JSON array in the `librespeed-cli` server format:

```json title="librespeed-servers.json"
[
  {
    "id": 1,
    "name": "Clouvider - London, UK",
    "server": "http://lon.speedtest.clouvider.net/backend",
    "dlURL": "garbage.php",
    "ulURL": "empty.php",
    "pingURL": "empty.php",
    "getIpURL": "getIP.php"
  }
]
```

## Scheduled tests

For all three providers, Netronome limits scheduled tests to 5 minutes. Neither `speedtest.timeout` nor `speedtest.librespeed.timeout` sets this limit. For Speedtest.net, the limit applies until Netronome makes its [final decision to save the result](#saving-results).

Netronome still applies the time limits for each part of the test. These include the [Speedtest.net download and upload limits](#speedtestnet).

If a scheduled Speedtest.net test [fails](#failed-tests), Netronome waits until the next scheduled time.

To set up schedules, see [Scheduling](/configuration/scheduling/).
