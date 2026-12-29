# flashpoint

Hot reload for an **API server with a web dev server beside it**, such as a Go API with a Vite/React front end: one command runs both, rebuilds the server when you save, and stops everything on one Ctrl-C.

![flashpoint's TUI: tabs for API, Web and All logs, and a status bar with a failed build](docs/demo.png)

## Quick start

1. **Install it:**

   ```
   brew install danielloader/tap/flashpoint
   ```

   Or use `go install github.com/danielloader/flashpoint/cmd/flashpoint@latest`. Binaries for macOS and Linux are on the [releases page](https://github.com/danielloader/flashpoint/releases).

2. **Write a `flashpoint.toml`** at the project root. It says how to build and run your server, which files to watch, how to start the dev server, and which port each one listens on. flashpoint detects nothing, so the file is the whole story:

   ```toml
   [api]
   build = "go build -buildvcs=false -ldflags=-w -o $OUT ./cmd/server"
   run = "$OUT"
   watch = ["**/*.go", "go.mod", "go.sum"]
   port = 8080

   [web]
   dir = "web"
   command = "pnpm run dev"
   port = 5173
   ```

   `$OUT` is a path flashpoint chooses for the build output. Your app keeps its own config: flashpoint only watches the ports, to know when each server is up, to link to them and to wait for the API port before a restart. It never sets them.

3. **Run `flashpoint`** in the project, or anywhere below it.

### What happens on save

flashpoint builds the new server in the background while the old one keeps answering. If the build fails, the old server stays up and the error appears in the status bar. If it succeeds, flashpoint stops the old server, waits for the port to be released, and starts the new one on the same port. The gap is the new server's start-up: a few tens of milliseconds, plus macOS's scan of each new binary unless you turn it off (see below). Vite keeps doing its own hot reload for the front end.

**macOS tip:** macOS scans the first launch of each new binary, which takes about 0.3–1s and lands in that gap. To remove it, enable your terminal app under System Settings → Privacy & Security → Developer Tools (and your editor too, if you run flashpoint from its terminal). If Terminal isn't in that list, `sudo spctl developer-mode enable-terminal` adds it.

[`examples/basic`](examples/basic) is a complete minimal project: a Go JSON API, a Vite React page and the `flashpoint.toml` for them. To try it, run `cd examples/basic/web && npm install && cd .. && flashpoint`.

## Ports

flashpoint needs to know the ports your API server and web dev server listen on: `api.port` and `web.port` in `flashpoint.toml`, which `--api-port` and `--web-port` override. flashpoint uses them to show the URLs, to tell when each server is ready (its port accepts connections), to wait for the API port to be free before starting a new build, and to serve the 503 page while no server is up. If a declared port never comes up, the status bar says so, for example "API not listening on :8080 (check --api-port)".

Choosing ports is your app's job. To run two checkouts side by side, configure each one to use different ports, then tell flashpoint: `flashpoint --api-port 8501 --web-port 5501`.

If a port is taken when flashpoint starts, it says which process holds it (read from the kernel's socket list, as `netstat` does) and exits with code 3. **It never kills the holder.**

## The TUI

On a terminal, flashpoint shows tabs for the **API** logs, the **Web** logs and **All** of them interleaved and labelled. Below the logs is a status bar:

- **API**: ● building (amber, showing elapsed time), ● ready (green, with "rebuilt in 1.4s"), or ● build failed / crashed / offline (red). A failed build also shows the first compiler error, and `e` jumps to it.
- **Web**: ● starting, ● ready or ● down.
- **The URLs** of the API and the web app, as OSC 8 hyperlinks. Click one, or press `o`.

| key | |
|---|---|
| `1` `2` `3`, `tab` | API, Web and All (or click a tab) |
| `↑` `↓` `pgup` `pgdn` `g` `G` | scroll; `G` returns to follow mode (the mouse wheel also scrolls) |
| `/` | filter lines (`esc` clears the filter) |
| `c` | clear the current tab |
| `e` | jump to the last build error |
| `r` | rebuild and restart the API now |
| `w` | restart the web dev server |
| `o` / `O` | open the web app / open the API |
| `m` | turn mouse capture on or off (off lets the terminal select text) |
| `q`, `ctrl+c` | stop everything and quit; pressing again leaves immediately |
| `?` | help |

## Plain mode

`--no-tui` prints labelled lines. It is also the default when stdout or stdin is not a terminal, when `CI` is set, or when `TERM=dumb`. This suits agents and CI logs:

```
flashpoint ▸ api http://localhost:8080 · web http://localhost:5173
api ▸ watching 2 packages of . in 3 directories
api │ 2026/10/02 15:01:06 listening on [::]:8080
api ▸ ready in 412ms (build 343ms, restart 22ms)
web │   VITE v8.3.2  ready in 733 ms
web ▸ ready on http://localhost:5173
api ▸ main.go changed; building
api ▸ build failed in 103ms; still serving the last good build
api │ ./main.go:20:6: syntax error: unexpected name main, expected (
api ▸ main.go changed; building
api ▸ ready in 801ms (build 752ms, restart 19ms)
```

Colour is used only on a terminal, and `NO_COLOR` turns it off.

## Configuration

flashpoint reads `flashpoint.toml` at the project root, the nearest directory at or above the current one that has one. The search stops at the git root, and flashpoint refuses a config owned by another user, because it runs the commands in it. The log's first lines name the config in use. Without one, flashpoint exits and says so. Unknown keys are rejected so a typo is caught, and every missing required key is named at once.

```toml
env_files = [".env", ".env.local", ".env.worktree"]  # read in order, last wins; every process gets them

[api]                        # required
build = "go build -tags=dev -buildvcs=false -ldflags=-w -o $OUT ./cmd/server"
                             # optional; runs under sh -c in the project root
run = "$OUT -v"              # required; runs under sh -c (args after -- are appended)
watch = ["**/*.go", "go.mod", "go.sum", "config/**/*.yaml"]
                             # required while watching; changes rebuild and restart
port = 8080                  # required; the port your server listens on, or "auto"
env = { LOG_LEVEL = "debug", DATABASE_URL = "postgres://localhost/${DB_NAME:-dev}" }
ready_timeout = "15s"        # then: "API not listening on :8080"
stop_signal = "SIGINT"       # sent to stop the old server
stop_timeout = "10s"         # then SIGKILL

[web]                        # optional; no [web], no dev server
enabled = true
dir = "web"                  # where command runs; default "."
command = "pnpm run dev"     # required; runs under sh -c
port = 5173                  # required; the port your dev server listens on, or "auto"
env = { VITE_FLAG = "1" }

[ports]                      # more ports your own processes listen on; each a number or "auto"
metrics = "auto"             # exported as $FLASHPOINT_PORT_METRICS

[[compose]]                  # docker compose stacks that are this worktree's own
files = ["docker-compose.yaml"]
services = ["postgres"]      # default: every service
project = "shop-${FLASHPOINT_NAME}"  # default $FLASHPOINT_NAME
env = { SEED = "small" }     # for compose's own ${VAR}; $FLASHPOINT_* are there already

[http]                       # optional; see HTTP capture
capture = false              # whether capture starts on; flashpoint http on|off switches it
max_body = "64KB"            # per body; the rest is cut and marked
redact_headers = ["X-Api-Key"]   # on top of Authorization, Cookie, Set-Cookie, Proxy-Authorization
redact_fields = ["password", "token"]  # JSON fields, form fields and query parameters

[test]                       # what flashpoint test runs
prepare = "go test -count=1 -exec true ./... >/dev/null"  # before queueing: compile, no slot held
command = "go test ./..."    # while holding a test slot
env = { TESTCONTAINERS_RYUK_DISABLED = "false" }

[watch]
enabled = true               # false: rebuild only on request
exclude = ["internal/gen/**", "**/*_test.go"]  # never rebuild for these
debounce = "150ms"

[logs]                       # paths are relative to the project root
dir = ".flashpoint/logs"     # api.log, web.log, flashpoint.log and all.log
api = ""                     # or name any stream's file on its own
web = ""
flashpoint = ""
all = ""
timestamps = true            # RFC 3339 prefix on each line
truncate = false             # append, with a session header
max_size = "10MB"            # then rotate to .1
```

### Containers

Most stacks have a database behind the server. `[[compose]]` runs docker compose stacks as part of the worktree's stack:

- **Start:** flashpoint runs `docker compose up -d --wait` while the first build runs, and the API starts only once the services are healthy. If they fail to start, the API stays offline with the error, and a reload tries again.
- **Stop:** when the stack stops, flashpoint runs `docker compose stop`, so the containers and volumes stay for next time. `flashpoint down --purge` removes them, data included.

Every container belongs to one worktree. The compose project name (default `$FLASHPOINT_NAME`, the worktree's name) keeps each worktree's containers and volumes apart, and **an ordinary compose file needs no changes**: under `flashpoint up`, flashpoint asks compose what the file says (`docker compose config`) and adds a small override of its own, which:
- **replaces the published ports** with free ones that stay the worktree's own,
- **removes `container_name`**, and renames volumes and networks whose `name` is fixed, which every worktree would otherwise share. `external: true` ones are shared on purpose and stay as they are.

A service with `network_mode: host` can't be kept apart, so flashpoint refuses it. Run without the daemon, or with plain `docker compose up`, the file's own ports stand.

The config refers to each service by name:

| | |
|---|---|
| `FLASHPOINT_ADDR_<SERVICE>` | `localhost:<port>`, for the stack's own processes |
| `FLASHPOINT_URL_<SERVICE>` | an HTTP service's address for a browser: `http://dex.<worktree>.localhost:8000` |

```toml
[api.env]
DATABASE_URL = "postgres://app:app@${FLASHPOINT_ADDR_POSTGRES}/app"

[[compose]]
files = ["docker-compose.yaml"]
```

A service with several ports has one such pair for its main port, the first, and more for the others, such as `FLASHPOINT_ADDR_RUSTFS_9001`. The label `flashpoint.port: "9001"` makes another port the main one, and `flashpoint.protocol: http`, `postgres` or `tcp` corrects flashpoint's guess at its protocol.

**A service that must know its own address,** such as an OIDC provider's issuer, takes the variable in the compose file, with a default for plain compose. Compose's inline `configs:` with `content:` are interpolated too:

```yaml
configs:
  dex:
    content: |
      issuer: http://${FLASHPOINT_ADDR_DEX:-localhost:5556}/dex
```

The address above is a `localhost` port because a browser and the API must agree on the issuer, and a Go or Node program can't count on finding `dex.<worktree>.localhost`. To have the hostname there, make the app treat `*.localhost` as this machine in development, as browsers do (in Go, a `DialContext` that swaps in `127.0.0.1`), and use `FLASHPOINT_URL_DEX`.

**Initialising a service** (a bucket, a database extension, a seed) belongs in a compose [`post_start` hook](https://docs.docker.com/compose/how-tos/lifecycle/), not in flashpoint:
- **It's waited for:** `docker compose up --wait` waits for the hook, and fails if the hook fails. So the API starts only once the hook has finished, and a failing hook keeps the API offline with its output, as a failed container does.
- **It runs in the service's container,** with that image's tools.
- **No ordering:** Docker gives no order between the hook and the service starting, so make the hook wait for the service first.
- **Make it repeatable:** it runs each time the container starts.

```yaml
rustfs:
  post_start:
    - command: ["sh", "-c", "until curl -sf http://localhost:9000/health; do sleep 0.5; done; curl -sf -X PUT … http://localhost:9000/my-bucket"]
```

Plain `docker compose up`, without flashpoint, runs it too.

### Build and run

`api.build` runs with `$OUT` set to a fresh path in flashpoint's cache directory. When it succeeds, that file becomes the one `api.run` sees as `$OUT`, so a failed build never touches the running server's binary. If the build writes a file at `$OUT`, flashpoint compares it with the running one and skips the restart when they are identical. A build that writes elsewhere still works, but it always restarts.

Leave `api.build` out for a server with nothing to build, such as one run by an interpreter: a change to a watched file then only restarts `api.run`.

`api.watch` patterns are relative to the project root. `*` matches within a path segment and `**` matches any number of segments. `node_modules` and directories starting with `.` are never watched. A directory created while flashpoint runs is picked up as soon as it appears.

Older configs used `api.main`, `api.build_flags`, `api.args` and `watch.include`. flashpoint rejects them, and the error says what to write instead.

### Environment

A stack's environment comes from its env files and its config, not from the shell that started it. The same worktree gets the same values from any terminal, and a secret in an agent's shell never reaches its stack.

Each process starts from these layers, with later ones winning:

1. **From the shell, only what tools need to run:** `PATH`, `HOME`, `USER`, `SHELL`, `TMPDIR`, `TERM`, `TZ`, the locale (`LANG`, `LC_*`), `SSH_AUTH_SOCK`, `XDG_*`, Go's settings (`GO*`, `CGO_*`), Node's (`NODE_*`, `NVM_*`, `npm_config_*`), version managers' (`ASDF_*`, `MISE_*`) and Docker's (`DOCKER_HOST`, `DOCKER_CONTEXT`, `DOCKER_CONFIG`, …). A worktree that pins a Node or Go version through nvm or asdf keeps it.
2. **The env files,** in order (below).
3. **flashpoint's own variables** (below), which no file can override.
4. **The process's own entries:** `api.env`, `web.env` or `[[compose]] env`. Their values expand `$VAR`, `${VAR}` and `${VAR:-default}` against the layers above, so `DATABASE_URL = "postgres://localhost/${DB_NAME:-dev}"` takes `DB_NAME` from an env file, or `dev` without one.

flashpoint never sets your app's port. It adds a few variables the config can use:

- `FLASHPOINT_API_PORT` and `FLASHPOINT_WEB_PORT`, the two ports, and `FLASHPOINT_PORT_<NAME>` for each `[ports]` entry.
- `FLASHPOINT_API_ENDPOINT`, where the stack's own processes should call the API, such as Vite's `/api` proxy. Under the daemon it goes through the [gateway](#running-several-worktrees-at-once), so [HTTP capture](#http-capture) sees those requests; otherwise it is `http://localhost:<api port>`.
- `FLASHPOINT_ADDR_<SERVICE>` and `FLASHPOINT_URL_<SERVICE>` for each compose service (see [Containers](#containers)).
- `FLASHPOINT_NAME`, the worktree's name: its directory's name, or `flashpoint up --name`.
- `FLASHPOINT_WEB_URL`, `FLASHPOINT_API_URL` and `FLASHPOINT_URL_<NAME>`, where a browser reaches each server: the gateway's hostnames, or `http://localhost:<port>` outside the daemon. Use them for the app's public URLs, not for calls between processes.
- `OUT`, the build output, for `api.build` and `api.run`.
- `FORCE_COLOR=1`, for the web dev server in the TUI, so that Vite keeps its colours although its output goes to a pipe.

With `port = "auto"`, flashpoint picks a free port, and the config passes it on:

```toml
[api]
port = "auto"
env = { PORT = "${FLASHPOINT_API_PORT}" }

[web]
port = "auto"
command = "pnpm run dev --host 127.0.0.1 --port $FLASHPOINT_WEB_PORT --strictPort"
env = { API_TARGET = "${FLASHPOINT_API_ENDPOINT}" }   # for Vite's /api proxy
```

### Env files

`env_files` lists dotenv files, relative to the project root. They're read in order, a later file wins, and a missing file is skipped, as most tools that take several `.env` files do. Every process of the stack gets the result: the build, the API, the web server and compose.

A common chain is `[".env", ".env.local", ".env.worktree"]`:
- `.env` holds the project's committed defaults.
- `.env.local` holds your machine's own values.
- `.env.worktree` holds one worktree's own values, such as its database name or a feature flag.

Gitignore `.env.local` and `.env.worktree`: they can hold secrets.

A running process's environment can't be changed from outside, so flashpoint restarts the API when an env file changes, without rebuilding, since the binary is the same. The web server restarts as well if its environment changed.
- **Logging:** the log names the variables that changed, never their values: `api ▸ .env.worktree changed (DATABASE_URL); restarting`.
- **No change:** if no value changed (say, a comment edit), nothing restarts.
- **Errors:** if a file no longer parses, the error is logged and the stack keeps its previous environment.
- **Reload:** `flashpoint reload` re-reads the files as well.
- **Compose:** stacks read the files when they start, so a change reaches containers at the next `up`.

Older configs used `api.env_file`, which only the API got. flashpoint now rejects it and names `env_files` instead.

### Flags

```
flashpoint [flags] [-- server args]
  -C dir                 run in dir
  --api-port N           the port your API server listens on (overrides api.port)
  --web-port N           the port your web dev server listens on (overrides web.port)
  --no-web               run the API only
  --no-tui               plain output
  --watch=false          rebuild only on SIGUSR1 or `flashpoint reload`
  --log-dir dir          api.log, web.log, flashpoint.log, all.log
  --log-api|--log-web|--log-flashpoint|--log-all path
  --log-timestamps=false
  --log-truncate
  --log-max-size 10MB
  --version

flashpoint reload [--wait] [--timeout 60s] [--web] [-C dir]
flashpoint logs api|web|flashpoint|all [-n 100] [--since-build] [-C dir]
flashpoint status [--json] [-C dir]
```

Arguments for your server go after `--`, as in `flashpoint -- -v`. Any other word is rejected as an unknown command, so a typo like `flashpoint relaod` exits with code 2 instead of starting a stack.

### Exit codes

| code | meaning |
|---|---|
| 0 | stopped cleanly (`q`, Ctrl-C, SIGTERM or SIGHUP) |
| 1 | could not start: no `flashpoint.toml`, and similar |
| 2 | bad flags, or a `flashpoint.toml` that is invalid or incomplete |
| 3 | a port is already in use |

`flashpoint reload`, `flashpoint logs` and `flashpoint status` exit with 0 on success, 1 when the build failed or the API did not come up, 4 when no flashpoint is running for the project, and 124 when `--timeout` runs out.

## Driving flashpoint from an agent or script

By default flashpoint rebuilds on every save. An agent that edits several files in a row may prefer to say when: run with `--watch=false` (or `watch.enabled = false`) and trigger rebuilds yourself. The triggers also work with watching on.

| | |
|---|---|
| `kill -USR1 $(cat .flashpoint/pid)` | fire and forget; no dependencies |
| `flashpoint reload` | the same, from the CLI |
| `flashpoint status [--json]` | what is running, its state and URLs; exit 4 when nothing is |
| `flashpoint env [NAME]` | the stack's `FLASHPOINT_*` variables, or one's value: `psql "postgres://app:app@$(flashpoint env FLASHPOINT_ADDR_POSTGRES)/app"` |
| `flashpoint reload --wait` | blocks until the build is done: exit 0 once the new API answers, 1 with the compiler errors on stderr if it failed |
| `curl --unix-socket .flashpoint/ctl -X POST 'http://flashpoint/reload?wait=1'` | the same over HTTP: `200 {"ok":true,"buildMs":812,…}`, or `422` with `"errors": [...]` |

A rebuild on request takes the same path as a save: the old server keeps serving while the new one builds. The log says why each build ran: `reload requested (signal)` or `(cli)`. `SIGUSR2` (or `flashpoint reload --web`) restarts the web dev server. `SIGHUP` still means quit, because closing a terminal sends it.

flashpoint keeps its per-project state in `.flashpoint/` at the project root. That directory holds `pid`, the control socket `ctl`, and log files if you ask for them, plus a `.gitignore` of its own so you never commit it. The watcher ignores it. The control socket is a unix socket (mode 0600) that speaks plain HTTP:

| | |
|---|---|
| `POST /reload[?wait=1]` | rebuild; with `wait`, 200 when ready, 422 on a build failure |
| `POST /restart-web` | restart the dev server |
| `GET /status` | the API and web states, the URLs, the last build and ready times, the log paths |
| `GET /logs/{api,web,flashpoint,all}?n=100&since_build=1` | the tail of a stream (also `flashpoint logs`); a compose service's name gives its container's log, and `&follow=1` keeps following that |
| `GET /http?n=20&failed=1&since_build=1&path=/api[&follow=1]` | captured exchanges, one JSON object per line (also `flashpoint http`) |
| `GET /http/{id}` · `GET /http/capture` · `POST /http/capture` (`on` or `off`) | one exchange; the capture state; switch capture |

There is no TCP control port for now. An opt-in `--control-addr` with a token, for containers, could come later.

### One log file per stream

`--log-dir .flashpoint/logs` is the recommended setup for agents. It writes `api.log` (the server's output), `web.log` (Vite's), `flashpoint.log` (builds, restarts, reloads and compiler errors) and `all.log` (all of them, labelled). Each line gets a timestamp and has its colours stripped (the terminal keeps them). Each file is flushed per line, so `tail -f` is live. Every build is bracketed in `api.log` and `flashpoint.log`:

```
2026-10-02T15:04:02.113+01:00 --- build #12 started (cli)
2026-10-02T15:04:02.508+01:00 ./internal/api/hello.go:21:9: undefined: greeting
2026-10-02T15:04:02.508+01:00 --- build #12 failed in 395ms
```

So `flashpoint logs api --since-build` (or a `grep` from the last marker) shows only what the last build did. The files are written in TUI and plain mode alike. A write error is reported once, and it never blocks a child. If the disk falls behind, lines are dropped and counted.

```
flashpoint --watch=false --log-dir .flashpoint/logs
# … edit …
flashpoint reload --wait && tail -n 50 .flashpoint/logs/api.log
```

### With Claude Code

This hook in `.claude/settings.json` rebuilds after every edit. When the build fails, the compiler errors go back to Claude: exit code 2 feeds a PostToolUse hook's stderr to the model. When flashpoint isn't running, the hook stays quiet.

```json
{
  "hooks": {
    "PostToolUse": [
      {
        "matcher": "Edit|MultiEdit|Write",
        "hooks": [
          {
            "type": "command",
            "command": "flashpoint reload --wait --timeout 90s >/dev/null; rc=$?; [ $rc -eq 1 ] && exit 2; exit 0"
          }
        ]
      }
    ]
  }
}
```

If you'd rather not use a hook, end the agent's edit step with `flashpoint reload --wait`, and read `flashpoint logs api -n 50` when it fails.

## HTTP capture

An agent debugging an HTTP contract needs the requests and responses as they were, headers and bodies. Under `flashpoint up`, the [gateway](#running-several-worktrees-at-once) can record what reaches the API. Capture is off until you turn it on, and switching it restarts nothing:

```
flashpoint http on                      # start recording; it returns once recording has begun
curl http://api.demo.localhost:8000/orders -d '{"sku":"x"}'
flashpoint http                         # the last 20 exchanges, one line each
flashpoint http --failed --since-build  # 4xx, 5xx and no-answer from the latest build
flashpoint http show 12                 # one exchange in full: request line, headers, bodies
flashpoint http off
```

```
#12   b3   15:04:02.113  POST   /orders  422  3.1ms  req 13B  resp 41B
```

**What is seen.** Requests to the API's hostname, `$FLASHPOINT_API_URL`, and to `$FLASHPOINT_API_ENDPOINT`. Point Vite's `/api` proxy at the endpoint and what the browser asks is recorded too. Requests straight to the API's own port are not.

**What's recorded,** per exchange: an id, the time, the build that answered (so `--since-build` means what your latest running build answered), the method and URL, both sets of headers, both bodies, the status, the duration, the sizes and whether a body was cut. Bodies are kept for text only (JSON, text, forms, XML, event streams), up to `max_body` each; others are recorded by size and content type. A gzip body is decoded for the record only. A stream is recorded once it ends, and of a WebSocket only the upgrade is.

**Redaction** happens before anything is stored. `Authorization`, `Cookie`, `Set-Cookie` and `Proxy-Authorization` are always masked, plus any `redact_headers`. So are the OAuth tokens, and the codes and state of a sign-in, wherever they appear in a URL, form or JSON body. Any `redact_fields` are masked in JSON bodies (at any depth, even in a body cut at the cap), in form bodies and in the query string. The client and the app always see the real values.

```toml
[http]
redact_fields = ["password", "token"]
```

**Storage.** The latest 500 exchanges are kept in memory for the CLI, and every one is appended to `.flashpoint/logs/http.jsonl` (readable by you alone), one JSON object per line, rotated at `logs.max_size` like the log files.

| | |
|---|---|
| `flashpoint http [-n 20] [--failed] [--since-build] [--path /api/x]` | list exchanges, oldest first; `-n 0` lists every one kept |
| `flashpoint http ... --json` | the same, one JSON object per line, for `jq` |
| `flashpoint http ... -f` | keep printing new exchanges as they come |
| `flashpoint http ... --har` | export them as a HAR 1.2 file, for browser dev tools and HAR viewers |
| `flashpoint http show <id> [--json]` | one exchange in full; JSON bodies are indented |
| `flashpoint http on\|off\|status` | switch capture, or show its state, the API's URL and the file |

Each worktree has its own capture state. `flashpoint http` exits 4 when no flashpoint runs for the project, and 1 when there is no gateway, as outside the daemon.

## Running several worktrees at once

When several agents each work in their own git worktree, one daemon can run every worktree's stack. It gives each one ports from a shared pool, limits how many builds run at once, and streams every worktree's logs to one dashboard.

```
cd ~/src/shop.wt/feat-auth && flashpoint up --wait   # starts the daemon if needed
cd ~/src/shop.wt/fix-cart  && flashpoint up --wait
flashpoint ls                                        # every worktree: state, URLs
flashpoint logs --all -f                             # every worktree's logs, labelled
flashpoint dash                                      # the dashboard
flashpoint down                                      # stop this worktree's stack
```

Give each server its own port with `port = "auto"`, and name any more that your own processes listen on in `[ports]` (see [Environment](#environment)). Containers need nothing (see [Containers](#containers)). The daemon takes the ports from 41000–41999 and never hands one port to two worktrees. Inside a worktree, `flashpoint reload --wait`, `flashpoint logs` and `flashpoint status` work as they do in standalone mode.

| | |
|---|---|
| `flashpoint up [--name n] [--wait] [--timeout 2m]` | register this worktree and start its stack. Running it again with the same environment changes nothing. The name, which defaults to the directory's name, appears in the dashboard. `--wait` exits 0 once the API is ready and 1 if the first build fails. |
| `flashpoint down [name...] [--all] [--purge]` | stop stacks and unregister them; with no name, this worktree's. `--purge` also removes their compose containers and volumes. |
| `flashpoint ls [--json]` | every worktree, with its state, ports and URLs |
| `flashpoint logs [stream] --all [-f]` | every worktree's logs, each line labelled with its worktree; `-f` keeps following |
| `flashpoint test [-- command]` / `test --queue` | run the tests once a test slot is free (below), or show the queue |
| `flashpoint dash [name]` | the dashboard (below) |
| `flashpoint daemon [--builds 2] [--tests 2] [--router-port 8000] [--postgres-port 5432]` / `daemon stop` | run the daemon in the foreground, or stop it and every stack |

**Each worktree gets hostnames,** the same for its containers as for its own servers, on ports every worktree shares:

| | |
|---|---|
| `http://<name>.localhost:8000` | the worktree's web dev server (its API if it has none) |
| `http://api.<name>.localhost:8000` | its API |
| `http://<port>.<name>.localhost:8000` | a `[ports]` entry, with `_` written `-`: `portal-web.demo.localhost:8000` |
| `http://<service>.<name>.localhost:8000` | an HTTP compose service: `dex.demo.localhost:8000` |
| `<service>.<name>.localhost:5432` | its Postgres, for `psql` and database clients |
| `http://localhost:8000` | a page listing every worktree and its links |

`flashpoint status` in a worktree lists its own. The gateway behind them is one [Traefik](https://traefik.io) container that the daemon starts, tells what to route, and removes when it stops. It works the same on macOS and Linux, listens on loopback only, and needs no access to the Docker socket.

- **Names are for people, addresses for processes.** Browsers, curl and `psql` on macOS find `*.localhost` by themselves or through your network's DNS, but a program can't count on it. So the stack's own processes use `FLASHPOINT_ADDR_<SERVICE>` and `FLASHPOINT_API_ENDPOINT`, which need no lookup.
- **Cookies:** browsers keep cookies per hostname but not per port. So worktrees on `localhost:<port>` overwrite each other's sign-in, and worktrees on their own hostnames don't. Point the app's public URL at its hostname to get this: `PUBLIC_URL = "${FLASHPOINT_WEB_URL}"`.
- **Dev servers must listen on `127.0.0.1`,** as on macOS a container can't reach `::1`, where Vite listens by default: add `--host 127.0.0.1`. flashpoint says so when it finds one.
- **Requests wait out an API restart.** While nothing listens, the gateway tries again until the new server answers. One that reaches the old server at the instant it stops can still get a 502, which is rare outside a load test.
- **Databases:** Postgres says which host it wants when it uses TLS, so every worktree's can share 5432: ask for `sslmode=require` (the certificate is Traefik's own). If 5432 is taken, the gateway uses 15432 or 25432. MySQL, Redis and the like can't say, so they're reached on their own port, which `flashpoint status` shows.
- **OIDC providers:** a provider may need each worktree's callback registered, since many accept any `localhost` port but not a subdomain. Dex is one. `${FLASHPOINT_WEB_URL}` in the compose file fills it in.
- **Changing the ports:** `flashpoint daemon --router-port N` (or `$FLASHPOINT_ROUTER_PORT`) and `--postgres-port N`. `--router-port 0` turns the gateway off.
- **Without it,** when there is no Docker, port 8000 is taken, or Docker on Linux runs in a virtual machine (Docker Desktop, some WSL setups), everything still runs: each server is on its own `localhost` port, the URL variables say so, and only HTTP capture is missing.

**In CI** the same commands bring a stack up for browser or API tests. On a GitHub Actions `ubuntu` runner, which has Docker:

```yaml
- run: go install github.com/danielloader/flashpoint/cmd/flashpoint@latest
- run: flashpoint up --name ci --wait --timeout 5m
- run: curl -f http://api.ci.localhost:8000/healthz
- if: failure()
  run: flashpoint logs all -n 0
- if: always()
  run: flashpoint down --purge
```

`curl` and browsers find `*.localhost` by themselves; for other clients, take an address from `flashpoint env`.

**Tests share a queue.** Integration tests that start containers are heavy, and a machine runs only a couple of suites well at once. `flashpoint test` runs `[test] command` only while it holds one of the daemon's test slots (two by default: `flashpoint daemon --tests N` or `$FLASHPOINT_TEST_SLOTS`). Runs are served first come, first served.

- **Waiting:** a run says where it is on stderr, so its stdout stays the test output. It reports again whenever its position changes, and every 30 seconds:
  ```
  flashpoint ▸ test queued: position 2 of 3 · running: demo-alpha 1m12s, demo-bravo 40s · waited 31s
  flashpoint ▸ test slot granted after 2m4s; running sh -c task test
  flashpoint ▸ tests passed in 3m1s
  ```
- **Before queueing,** `[test] prepare` runs first without a slot, so compiling doesn't spend one. It's skipped for a command after `--`.
- **The slot** belongs to the run's connection to the daemon. A run that is killed frees it at once, and Ctrl-C while waiting leaves the queue.
- **Exit code:** `flashpoint test` exits with the tests' own exit code. `flashpoint test -- go test ./pkg/...` runs another command under the same queue.
- **Seeing the queue:** `flashpoint test --queue` prints it, and `ls` and the dashboard show it too.

**The dashboard** opens on a table of every worktree: the API and web state, the last build and the URL. A failed build shows its first compiler error under its row, and a build waiting for a free slot shows as queued. `enter` opens a worktree's logs, in the same tabs as the standalone TUI, and `[` and `]` move between worktrees. `a` shows every worktree's logs together. `r`, `w` and `o` rebuild, restart the web server and open the app, and `d` twice stops a worktree. `q` and Ctrl-C only detach: the stacks keep running.

**A worktree with a stack up can't be removed.** `flashpoint up` locks the worktree in git, exactly as `git worktree lock` does, and `flashpoint down` unlocks it. While the stack is up, `git worktree remove`, even with `--force`, refuses and says what to do:

```
fatal: cannot remove a locked working tree, lock reason: flashpoint: demo-alpha's stack is up; run flashpoint down in /src/shop.wt/demo-alpha first
```

So an agent brings its stack down before it removes its worktree. Notes:
- **How:** flashpoint writes git's lock file itself, without running git, and removes only locks it made. A worktree someone else locked keeps that lock.
- **Restarts:** the lock stays across daemon restarts, since the worktree is still registered.
- **Scope:** only linked worktrees are locked; the main checkout isn't removed this way.
- **Forcing:** `git worktree remove -f -f` still forces past it, as it does any lock.

**A removed worktree loses its stack anyway.** A lock doesn't stop `rm -rf` or `-f -f`, so the daemon also checks every 15 seconds that each worktree still has its `flashpoint.toml`. After two misses in a row, it removes the whole stack:
- **Processes:** it stops the stack.
- **Containers:** it removes the compose containers, volumes and network by project name, with no compose file needed.
- **Registration:** it frees the ports, unlocks git's record of the worktree so `git worktree prune` can tidy it, and unregisters it.

`logs --all -f` and the dashboard say why. A worktree moved with `git worktree move -f -f` looks removed too: run `flashpoint up` in its new place, and it starts with fresh volumes.

**The daemon** keeps its socket, its log (`daemon.log`) and its registry in `~/.local/state/flashpoint` (or `$XDG_STATE_HOME/flashpoint`). The registry lists the worktrees that are up, with their ports, so a restarted daemon brings them back on the same URLs. `flashpoint daemon stop` returns once every stack has stopped. `up` sends only the shell variables that reach a stack (see [Environment](#environment)), so the registry holds no secrets. The directory is still private to you.

## How it works

The design comes from replacing air in a large Go + React project, with about 600 packages in the build graph and a 61 MB binary. There, every save cost 6–8 seconds and seconds of failed requests.

- **Build first, then restart.** The old server keeps serving during `go build`. A failed build changes nothing. The restart itself is stop (SIGINT, then SIGKILL after `stop_timeout`), a bounded wait of up to 2s for the API port to be free, and start. The new server counts as ready once its port accepts a connection. While no server is running at all, for example after a failed first build or a crash, flashpoint answers on the port with a `503` that carries the compiler output, and it releases the port before the next start.
- **Watch what you list.** `api.watch` names the files that matter, and nothing else triggers a build. A trailing 150 ms debounce turns a burst of saves into one build.
- **Skip restarts that change nothing.** If the build writes `$OUT` and the result is byte-identical to the running binary, nothing restarts. For Go, that covers same-content rewrites and comment edits outside the main package. An edit to the main package changes the binary's build ID, so it does restart.
- **Fast dev build flags for Go.** The examples build with `-buildvcs=false -ldflags=-w`. A handler edit took 1.30s to produce a binary this way, against 1.79s with the defaults (median of 10 interleaved rounds). Leave `-trimpath` out, so stack traces keep real paths.
- **Probing is cheap and bounded.** Readiness is one TCP connect per attempt, polling from 20 ms up to 250 ms, and every 2 s after `ready_timeout`. The web check backs off to 2 s and stops once Vite's port accepts. Nothing polls while idle. `GET /status` reports `probeDials`, and the tests assert that it stays at 0 over 10 idle seconds.
- **Nothing is left behind.** Each child runs under a small shim in its own process group. When flashpoint exits, even by `kill -9`, the shim stops the whole group: npm, its shell and node. No orphan is left holding a port.

In that project, a handler edit went from 6.6–8.0s to 2.4–2.7s until the API answered again. The earlier figure was air v1.62.0 with `delay = 2000` and `kill_delay = "2s"`.

## Compared with other tools

Each of these is a good tool. flashpoint is narrower: it covers only the Go API + Vite pair. Its restart is the same idea as theirs: stop the old process and start the new one, with a short gap. It is short because the build happens before the stop, which current air also does on macOS and Linux. The table reflects each project's README and source on 2026-10-02.

| | flashpoint | [air](https://github.com/air-verse/air) | [wgo](https://github.com/bokwoon95/wgo) | [gow](https://github.com/mitranim/gow) | [watchexec](https://github.com/watchexec/watchexec) |
|---|---|---|---|---|---|
| language | Go | Go | Go | Go | Rust |
| watch set | globs in `flashpoint.toml` | extensions, dirs and regexes in `.air.toml` | `-file`/`-dir` regexes (`.go` by default for `wgo run`) | `-w` dirs and `-e` extensions (default `go,mod`) | paths, extensions and filters; honours `.gitignore` |
| change batching | trailing debounce, 150 ms | fixed `delay` after the first event, then a flush ([engine.go]) | trailing debounce, 300 ms | none found | `--debounce`, 50 ms |
| old server during the build | keeps serving | keeps serving on macOS and Linux; stopped first on Windows ([engine.go]) | stopped, then rebuilt and rerun ([wgo_cmd.go]) | signalled, then `go run` again ([gow_cmd.go]) | not a build tool; `--restart` stops the command and runs it again |
| skips a byte-identical binary | yes, when the build writes `$OUT` | no | no | no | n/a |
| runs Vite beside the API | yes, labelled, one Ctrl-C | no (`[[build.rules]]` run commands on change) | yes, `:: wgo …` runs parallel watchers | run several instances | one command per instance |
| browser reload | no (Vite reloads the front end) | `[proxy]` injects a script into HTML responses | no | no | no |
| children's process group | own group via a shim; cleaned up even if flashpoint is SIGKILLed | own group, signalled on stop ([util_linux.go]) | own group, SIGTERM on stop ([util_unix.go]) | finds descendants with `ps` instead of groups | group (or session on macOS) by default; `--stdin-quit` exits when stdin closes |
| UI | TUI (tabs, filter, status, links) or plain | log output | log output | hotkeys in raw mode | `--interactive` keys |
| licence | MIT | GPL-3.0 | MIT | Unlicense | Apache-2.0 |

What happens to each tool's children when the tool itself is SIGKILLed is not documented for air, wgo, gow or watchexec, so the table does not claim it.

Choose air if you want one mature tool for any Go project with proxy-based live reload. Choose wgo or gow for something minimal. Choose watchexec for a general-purpose watcher in any language. It can also hold sockets across restarts with `--socket`, if you need zero refused connections.

[engine.go]: https://github.com/air-verse/air/blob/master/runner/engine.go
[util_linux.go]: https://github.com/air-verse/air/blob/master/runner/util_linux.go
[wgo_cmd.go]: https://github.com/bokwoon95/wgo/blob/main/wgo_cmd.go
[util_unix.go]: https://github.com/bokwoon95/wgo/blob/main/util_unix.go
[gow_cmd.go]: https://github.com/mitranim/gow/blob/master/gow_cmd.go

## Caveats

- **macOS and Linux only.**
- **Drain before exiting.** flashpoint stops the old server with SIGINT and waits for it. `http.Server.Serve` returns as soon as `Shutdown` begins, so a `main` that returns at that point cuts off requests still in flight. Wait for `Shutdown` to finish, as [`examples/basic`](examples/basic/main.go) does.
- **State held in memory is lost on each restart**, like any restart-based reloader.
- **There is a brief gap on each restart.** Requests during it are refused, and a browser or Vite's proxy may show an error, unless they come through the daemon's gateway, which tries again.
- **Commands run under `sh -c`**, so flashpoint needs `sh`, plus whatever your build, run and web commands use.

## Releasing

Push a `v*` tag. The Release workflow runs goreleaser, which publishes the archives and updates `Formula/flashpoint.rb` in [danielloader/homebrew-tap](https://github.com/danielloader/homebrew-tap). The tap step needs the `HOMEBREW_TAP_TOKEN` secret, and goreleaser skips that step when the secret is unset. Published assets are never replaced: every release is a new tag.

## Licence

[MIT](LICENSE)
