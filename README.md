# flashpoint

Runs your whole project in every git worktree at once: builds and runs its components, rebuilds each one when you save, starts its containers, and gives everything a hostname. It is made for several people, or several coding agents, working on one repository side by side.

![The page at http://localhost: three worktrees of one project, each with its components, containers, addresses, Git work and pull request](docs/worktrees.png)

## Quick start

1. **Install it:** `brew install danielloader/tap/flashpoint`, or `go install github.com/danielloader/flashpoint/cmd/flashpoint@latest`. Binaries for macOS and Linux are on the [releases page](https://github.com/danielloader/flashpoint/releases). It needs Docker. It also uses git, for the work not yet committed or pushed, and [`gh`](https://cli.github.com), if you have it, for pull requests.

2. **Write a `flashpoint.toml`** at the project root, with a table for each component:

   ```toml
   [api]
   build = "go build -o bin/api ./cmd/api"
   run   = "bin/api"
   watch = ["**/*.go", "go.mod", "go.sum"]

   [web]
   dir = "web"
   run = "npm run dev"
   ```

3. **Make each one listen on `$PORT`,** which flashpoint sets. For Vite, in `vite.config.ts`:

   ```ts
   server: { host: "127.0.0.1", port: Number(process.env.PORT), strictPort: true }
   ```

4. **Run `flashpoint`** in the project. In a directory called `alpha`, the API is now at `http://api.alpha.localhost` and the web app at `http://web.alpha.localhost`.

Do the same in another worktree and it gets its own names, ports, containers and data. [`examples/basic`](examples/basic) is a complete project to try.

## Addresses

**A name says where a request goes.** The part before the worktree is a component or a compose service:

| | |
|---|---|
| `http://api.alpha.localhost` | the component `[api]` of the worktree `alpha` |
| `http://dex.alpha.localhost` | its compose service `dex` |
| `postgres.alpha.localhost` | its Postgres, for `psql` and database clients |
| `http://anything.api.alpha.localhost` | `[api]` too, which can read the name: for tenants, or an S3 server's buckets |
| `http://alpha.localhost` | a page with links to everything in `alpha` |
| `http://localhost` | a page with every worktree: the state of each component and container, the [CPU, memory and disk](#cpu-memory-and-disk) each uses, how long its last build and reload took, the work not yet committed or pushed, and the branch's pull request, with a button to [suspend](#suspending-a-worktree) or resume each |

The names work on macOS and Linux with nothing to set up. Behind them is one [Traefik](https://traefik.io) container that flashpoint starts, tells what to route, and removes when its daemon stops. It listens on this machine only and needs no access to the Docker socket.

- **It uses ports 80 and 5432, or others if something has those.** `flashpoint up` then says which program has one, and what the addresses are instead, such as `http://web.alpha.localhost:40080`. They stay the same from then on, for as long as the usual port is taken. Write addresses with `$WORKTREE_HOST`, which has the port when there is one, and nothing else changes. To choose the ports yourself, use `flashpoint daemon --port N --postgres-port N`, or `$FLASHPOINT_PORT` and `$FLASHPOINT_POSTGRES_PORT`: flashpoint takes those or none.
- **Your programs may not find the names.** Browsers and curl know that `*.localhost` is this machine. Go, Node and others ask your network's DNS, which often doesn't. Either teach the program, in development, to use `127.0.0.1` for them ([`examples/basic/web/vite.config.ts`](examples/basic/web/vite.config.ts) does it for Vite's proxy; in Go, it is a `DialContext`), or give it `$FLASHPOINT_ADDR_API` and the like, which are `localhost:<port>`.
- **Listen on `127.0.0.1`.** On macOS a container can't reach `::1`, where Vite listens by default. flashpoint says so when it finds one.
- **Postgres needs TLS** to say which host it wants: use `sslmode=require` (the certificate is Traefik's own). The page and `flashpoint status` give the whole connection string, with the login from the compose file. That is a local database's password, but anyone who can use this machine can read it there. MySQL, Redis and others can't say, so they have a `localhost` port each, which `flashpoint status` shows.
- **Cookies** are kept per hostname, so signing in to one worktree doesn't sign you out of another.
- **Requests wait out a restart.** While nothing listens, the gateway tries again, for about 20 seconds, until the new build answers. One that reaches the old build at the instant it stops can still get a 502, which is rare outside a load test.
- **Git:** work counts as pushed once any remote has it. A project with no remote shows "committed" instead.
- **Pull requests** come from `gh`, if it is installed and signed in; without it there are none. GitHub is asked at most once a minute for each worktree, or after a commit or push, and only while something shows them.
- **`--port 0` runs without the gateway,** where Docker isn't available: everything is on its own `localhost` port, with no hostnames and no HTTP capture.

## Configuration

`flashpoint.toml` is the whole story: flashpoint detects nothing.

```toml
compose   = "docker-compose.yaml"           # or several: ["docker-compose.yaml", "deploy/dev.yaml"]
env_files = [".env", ".env.local", ".env.worktree"]

[env]                                       # for every component and the containers
PUBLIC_URL = "http://web.$WORKTREE_HOST"

[api]
build = "go build -o bin/api ./cmd/api"
run   = "bin/api"
watch = ["**/*.go", "go.mod", "go.sum"]

[api.env]                                   # for this component alone
DATABASE_URL = "postgres://app:app@$FLASHPOINT_ADDR_POSTGRES/app?sslmode=disable"

[worker]
build   = "go build -o bin/worker ./cmd/worker"
run     = "bin/worker"
watch   = ["**/*.go", "go.mod", "go.sum"]
address = false                             # it listens on nothing

[web]
dir = "web"
run = "npm run dev"

[test]
build = "go test -run '^$' ./..."
run   = "go test ./..."

[queues]                                    # how many of each may run at once
e2e = 1
```

### Components

Every table is a component, except `[env]`, `[test]` and `[queues]`. Its name is its hostname, so it's lower-case letters, digits and dashes. What you give it decides what flashpoint does:

| Given | On a change |
|---|---|
| `build`, `run` and `watch` | it builds, and restarts if the build succeeded. A failed build leaves the old one running |
| `run` and `watch` | it restarts: for an interpreted language |
| `run` | nothing: for a dev server that reloads itself. `flashpoint reload <name>` restarts it |
| `build` and `watch` | it builds: for generated code |

| Key | |
|---|---|
| `build`, `run` | shell commands. `run` must stay in the foreground |
| `watch` | globs from the project root: `*` matches within a path segment, `**` any number of them. Not above the root |
| `exclude` | globs that don't count. `**/*_test.go` and `**/testdata/**` never do, nor `node_modules`, `vendor` and directories starting with `.`, unless a `watch` names one. Exclude a large directory as `assets/**`: it is then not watched at all, which saves many file descriptors on macOS |
| `dir` | where the commands run; default the project root |
| `env` | variables for this component |
| `address` | `false` for one that listens on nothing |
| `ready_timeout` | how long it may take to listen before flashpoint says it doesn't; default `60s` |
| `stop_signal`, `stop_timeout` | default `SIGINT` for one that is rebuilt and `SIGTERM` for one that isn't, then `SIGKILL` after `10s` |

**A build that changes nothing restarts nothing,** when `run` starts with the path of the file it wrote, as `bin/api` does. A build can also write to `$OUT`, a path outside the project that `run` gets too: `build = "go build -o $OUT ."`, `run = "$OUT"`.

### Tests

`[test]` is what [`flashpoint test`](#queues) runs: `run`, after `build` if there is one. Tests get your shell's whole environment, unlike components, with `WORKTREE` and the variables in `[test.env]` added.

### Containers

`compose` names the project's compose files, and **an ordinary compose file needs no changes**. Each worktree gets its own containers and volumes, under the project name `fp-<worktree>`. flashpoint asks compose what the files say and adds a small override of its own, which:

- **replaces the published ports** with free ones,
- **removes `container_name`**, and renames volumes and networks whose `name` is fixed, which worktrees would otherwise share. `external: true` ones are shared on purpose and stay as they are.

**Several files are layered,** as with `docker compose -f a -f b`: each adds services or changes those of the files before it.

```toml
compose = ["docker-compose.yaml", "deploy/dev.yaml"]
```

- Only the files you list are read, so name `docker-compose.override.yaml` too if you have one.
- Relative paths inside them all start from the first file's directory, which is compose's rule.
- A file that isn't there is an error, unlike a missing env file.

A service with `network_mode: host` can't be kept apart, so flashpoint refuses it. Plain `docker compose up` still works as the file says.

- **Order:** the containers start while the first builds run, and components start once they are healthy. If they fail, a reload tries again.
- **Health checks:** give one to each service a component needs as it starts. The page shows a heart beside a container that has one, green while it is healthy and grey while it isn't. Without one, compose can only say that the container runs, not that it answers. For what that misses, a component that exits within 30 seconds of the containers coming up is started again up to three times, after 1, 2 and 4 seconds. Later, a crash is reported at once, as it is then most likely the code's.
- **Stopping** keeps containers and volumes for next time. `flashpoint down --purge` removes them, data included.
- **Run-once services,** such as a migration, may finish: components start once each has exited with success and the rest are healthy.
- **Several replicas** have no address, as they cannot share one port. Other containers reach them as usual.
- **Several ports:** a service's name reaches its first one, and `rustfs-9001.alpha.localhost` another. The label `flashpoint.port: "9001"` makes another the first, and `flashpoint.protocol: http`, `postgres` or `tcp` corrects flashpoint's guess at what it speaks.
- **A service that must know its own address,** such as an OIDC issuer, takes it from `[env]`, which compose gets too. Compose fills in inline `configs:` as well:

  ```yaml
  configs:
    dex:
      content: |
        issuer: ${OIDC_ISSUER:-http://localhost:5556/dex}
  ```
- **Setting a service up** (a bucket, an extension, a seed) belongs in a compose [`post_start` hook](https://docs.docker.com/compose/how-tos/lifecycle/). flashpoint waits for it, and a failing one stops the start with its output. It runs each time the container starts, in no set order with the service, so make it wait for the service and safe to repeat.

### Environment

The same worktree gets the same environment from any terminal. Later ones win:

1. **From the shell, only what tools need:** `PATH`, `HOME`, the locale, `SSH_AUTH_SOCK`, and Go's, Node's, Docker's and version managers' settings, except any named like a secret, such as `NODE_AUTH_TOKEN`. A secret in an agent's shell never reaches its stack.
2. **`[env]`**, for every component and compose.
3. **The component's own `env`.**
4. **The env files,** in order, so you can override anything on your own machine. A missing one is skipped. Gitignore `.env.local` and `.env.worktree`.
5. **flashpoint's own,** which nothing overrides:

| | |
|---|---|
| `WORKTREE` | the worktree's name: its directory's, or `flashpoint up --name` |
| `WORKTREE_HOST` | the end of its hostnames, such as `alpha.localhost`, and the port if that isn't 80: `http://web.$WORKTREE_HOST` |
| `PORT` | where this component should listen |
| `FLASHPOINT_ADDR_<NAME>` | the `localhost:<port>` of each component and service, for a program that can't find the names |

Values in `flashpoint.toml` expand `$VAR`, `${VAR}` and `${VAR:-default}` from the others, those beside them included.

**Changing an env file restarts** the components it matters to, without a rebuild. The log names the variables that changed, never their values. Containers read the files when they start, so a change reaches them at the next `flashpoint up`, which starts those it matters to again.

## Commands

| | |
|---|---|
| `flashpoint` | `up`, then the dashboard on this worktree. A stack that runs is left as it is |
| `flashpoint up [--name n] [--wait]` | run this worktree. `--wait` exits 0 once every component and container is ready, and 1 with the reason if one fails. If this shell's `PATH` or the like differs from the one the stack was started from, it restarts it, and says so |
| `flashpoint down [name...] [--all] [--purge]` | stop it. `--purge` also removes its containers and volumes |
| `flashpoint suspend [name...] [--all]` | stop it until the next `up`, which resumes it as it was ([below](#suspending-a-worktree)) |
| `flashpoint reload [component...] [--wait]` | rebuild now. Those you name always restart; without a name, every one flashpoint rebuilds does if its build changed something. With `--wait`, a failure prints the compiler errors and exits 1 |
| `flashpoint status [--json]` | its components, containers and addresses |
| `flashpoint logs <name> [-n 100] [--since-build] [-f]` | the log of a component or a container; `flashpoint` for what flashpoint did, `all` for everything |
| `flashpoint http …` | its requests and responses ([below](#http-capture)) |
| `flashpoint env [NAME]` | flashpoint's own variables, or one's value |
| `flashpoint test [--no-build] [-- command]` | run the tests once a slot is free ([below](#queues)) |
| `flashpoint queue [keyword] [--max n] -- command` | run any command once few enough of its kind run ([below](#queues)). Without a command, list the queues; `--cancel id` ends one of the commands in them |
| `flashpoint ls [--json]` | every worktree, with its state, its uncommitted and unpushed work, and its pull request |
| `flashpoint logs [name] --all [-f]` | every worktree's logs, labelled |
| `flashpoint dash [name]` | the dashboard; `q` detaches |
| `flashpoint daemon [--builds 2] [--queue test=2] [--port 80] [--postgres-port 5432]` | run the daemon in the foreground. `up` starts one by itself |
| `flashpoint daemon stop` | stop it and every stack |

Exit codes: 0 success, 1 a failure, 2 a mistake in the command or the config, 3 a port is taken, 4 nothing is running here, 124 `--timeout` ran out. `flashpoint test` and `flashpoint queue` pass on [the exit code of what they run](#exit-codes) instead.

![The dashboard's list: four worktrees with the state of each component, Git work, queues, CPU, memory and address](docs/dashboard.png)

**The dashboard** lists every worktree with the state of each component, its Git work (`●3` files not committed, `↑2` commits no remote has), and a failed build's first error under its row. `enter` opens one: a tab with everything and a tab for each component, `/` to filter, `e` to jump to the error, `H` for its captured requests. `r` rebuilds and restarts what is shown, even if nothing changed, and `o` opens it. `s` suspends a worktree in the list, or resumes it. `q` only detaches, and `?` in a worktree lists every key.

![The dashboard on one worktree: a tab of logs for each component, and a failed build](docs/demo.png)

### CPU, memory and disk

The page draws the CPU, memory and disk that each component and container has used over the last five minutes. Everything a component started counts together, such as npm and node, and so does building it. What a worktree runs in a [queue](#queues) is in its total. A worktree's total is beside its name, and in the dashboard, in a terminal at least 130 columns wide.

- **Only while someone looks:** flashpoint measures every 3 seconds while the page is in view or the dashboard is open, and stops 10 seconds later. So the charts start empty, and a gap is a time when nobody was looking.
- **CPU** is a percentage of one core, so four busy cores are 400%. **Memory** is what Activity Monitor shows on macOS, and on Linux what a process doesn't share with others. A container's leaves out cached files, as `docker stats` does.
- **Disk** is what is read from and written to it, not what comes from memory. On macOS, some of what very short processes write is missed, as a compiler's may be.
- **Containers that tests start** with testcontainers for Go count as the queued run that started them. Those of its other languages, or started otherwise, do not: nothing says whose they are.
- **Each chart has its own scale,** from zero to a little over its highest point. Hover over one for its peak.

## For agents and scripts

One agent's work in its own worktree, from the task to the merge:

```mermaid
flowchart TD
    start([Agent gets a task]) --> tree["git worktree add"]
    tree --> up["flashpoint up --wait"]
    up --> edit["Edit the code"]
    edit --> reload["flashpoint reload --wait"]
    reload --> built{"Exit code 0?"}
    built -- no --> logs["flashpoint logs api --since-build"]
    logs --> edit
    built -- yes --> try["Try it at http://web.alpha.localhost"]
    try --> works{"Does it work?"}
    works -- no --> http["flashpoint http on, and try again<br/>flashpoint http --failed<br/>flashpoint logs api"]
    http --> edit
    works -- yes --> test["flashpoint test"]
    test --> pass{"Exit code 0?"}
    pass -- no --> edit
    pass -- yes --> push["Commit, push, open a pull request"]
    push --> review{"What next?"}
    review -- "wait for review" --> suspend["flashpoint suspend"]
    suspend -- "changes asked for:<br/>flashpoint up --wait" --> edit
    review -- merged --> down["flashpoint down --purge"]
    down --> remove(["git worktree remove"])
```

`flashpoint reload --wait` after an edit says whether it built, and `flashpoint logs api --since-build` what the new build said. Saves are built as they come, so the reload usually waits for a build already under way rather than start another.

When it won't need its stack for a while, an agent can run `flashpoint suspend`, and `flashpoint up --wait` before it next does.

![Commands in a terminal: up, status, a reload whose build fails with exit code 1, one that is fine, and a queued command](docs/cli.png)

### Several agents at once

Agents don't need to know of each other. Each talks to the one daemon, which gives every worktree a stack of its own, and makes what they share take turns:

```mermaid
flowchart LR
    subgraph agents["Agents, each in its own worktree"]
        a["Agent A<br/>feat-auth"]
        b["Agent B<br/>fix-cart"]
        c["Agent C<br/>spike-search"]
    end
    subgraph stacks["Stacks: own ports, containers and data"]
        sa["feat-auth<br/>api, web, postgres"]
        sb["fix-cart<br/>api, web, postgres"]
        sc["spike-search<br/>api, web, postgres"]
    end
    subgraph turns["Shared, so they take turns"]
        slots["Builds<br/>2 at once"]
        queue["Queue test<br/>1 at once"]
    end
    a & b & c -- "up, reload, test" --> d{{"flashpoint daemon<br/>one for the machine"}}
    d --> turns
    d -- runs --> stacks
    you(["You, in a browser"]) --> gw["Gateway<br/>*.localhost"] --> stacks
```

When two want the same [queue](#queues), the second waits for the first:

```mermaid
sequenceDiagram
    participant A as Agent A (feat-auth)
    participant D as flashpoint daemon
    participant B as Agent B (fix-cart)
    A->>D: flashpoint test
    D-->>A: slot granted
    Note over A: the suite runs
    B->>D: flashpoint test
    D-->>B: queued, position 1 of 1
    Note over B: waits, and keeps its stack
    A->>D: the suite ends, or is killed
    D-->>B: slot granted
    Note over B: the suite runs
    B->>D: the suite ends
    Note over D: keeps how long each waited and ran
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

If you'd rather not use a hook, end the agent's edit step with `flashpoint reload --wait`, and read `flashpoint logs api --since-build` when it fails.

### Control socket

Each worktree has a unix socket at `.flashpoint/ctl`, readable by you alone, that speaks HTTP. That directory ignores itself in git.

| | |
|---|---|
| `POST /reload[?name=api][&wait=1]` | rebuild; with `wait`, 200 when ready and 422 on a build failure, with `errors` |
| `GET /status` | what `flashpoint status --json` prints |
| `GET /logs/{name}?n=100&since_build=1` | the tail of a log |
| `GET /env` | flashpoint's own variables |
| `GET /http`, `GET /http/{id}`, `POST /http/capture?state=on&name=api` | HTTP capture |

```
curl --unix-socket .flashpoint/ctl -X POST 'http://flashpoint/reload?wait=1'
```

## HTTP capture

An agent debugging an HTTP contract needs the requests and responses as they were, headers and bodies. The gateway can record them. Capture is off until you turn it on, and switching it restarts nothing:

```
flashpoint http on                      # returns once recording has begun
curl http://api.alpha.localhost/orders -d '{"sku":"x"}'
flashpoint http                         # the last 20 exchanges, one line each
flashpoint http --failed --since-build  # 4xx, 5xx and no answer, from the running build
flashpoint http show 12                 # one in full
flashpoint http off
```

```
#12   api b3   15:04:02.113  POST   /orders  422  3.1ms  req 13B  resp 41B
```

- **Whose requests:** those to the components flashpoint rebuilds, or to the ones you name: `flashpoint http on web dex`. It sees what goes through a hostname, not what goes straight to a port, so point a dev server's proxy at `http://api.$WORKTREE_HOST` to see what the browser asks.
- **What is kept:** the last 500 exchanges, and all of them in `.flashpoint/logs/http.jsonl`, readable by you alone and rotated at 10 MB. Text bodies are kept up to a limit; others only as a size and a type.
- **Secrets are masked before anything is stored:** `Authorization`, cookies, and anything whose name ends like a secret's (`X-Api-Key`, `sessionToken`, `new_password`, a presigned URL's signature), with the codes and state of a sign-in, in headers, URLs, forms and JSON. A secret under another name is recorded as it is.
- **Other forms:** `--json` for `jq`, `--har` for browser dev tools, `-f` to follow, `--path /api/x` to narrow.

## Queues

Some work is too heavy for every agent to do at once: a suite that starts containers, a browser, a large build. `flashpoint queue` runs a command only while few enough of its kind run, in any worktree on the machine. The rest wait, first come, first served:

```
flashpoint queue -- make images             # the queue "default", two at once
flashpoint queue e2e -- npx playwright test # the queue "e2e", a keyword of your own
flashpoint queue                            # what runs, waits, and how long the last ones took
```

**A keyword is a queue.** `test` runs one at a time, and any other, `default` included, two at once. The first of these that says otherwise wins:

1. `--max n`, for that command.
2. `flashpoint daemon --queue test=2`, or `FLASHPOINT_QUEUES="test=2,e2e=1"`, for a machine that can bear more, or less.
3. `[queues]` in `flashpoint.toml`, for the project.

**`flashpoint test`** runs the `run` command of `[test]` in the queue `test`. Its `build` runs first, without a slot, so compiling doesn't hold one up. That is skipped with `--no-build`, and for a command after `--`: `flashpoint test -- go test ./pkg/...`.

- **Make it the only way.** Nothing stops an agent from running the suite directly, so put the queue inside the task that everybody runs, around the heavy step alone: `flashpoint queue test -- go test ./...`. What runs in a slot and asks for one of the same keyword already has it, so `flashpoint test` can still run that task. CI has no need for a queue: leave it out there.
- **Waiting:** a run says where it is on stderr, so its stdout stays the command's. It reports again whenever its position changes, and every 30 seconds:
  ```
  flashpoint ▸ test queued: position 2 of 3 · running: demo-alpha 1m12s · waited 31s
  flashpoint ▸ test slot granted after 2m4s; running sh -c task test
  flashpoint ▸ tests passed in 3m1s
  ```
- **The slot** belongs to the run's connection to the daemon. A run that is killed frees it at once, and Ctrl-C while waiting leaves the queue.
- **Cancelling:** `flashpoint queue --cancel 12`, with an id from `flashpoint queue`, or `Cancel` on the page. A command that waits leaves the queue. One that runs is told to stop, with everything it started, and killed if that takes over 20 seconds; then its slot is free.
- **Seeing them:** `http://localhost` has a table for each queue: its slots, with what each run uses, and who waits for one. A worktree's own page lists the queues it is in, and for an hour after, how each command ended. `ls` and the dashboard show what is in them too.
- **How long it took:** each command's wait and its run are measured apart. `flashpoint queue` lists the last ones, with their exit codes, and `--json` the last 500. They are in `queue.jsonl` in the daemon's [state directory](#the-daemon), without the commands themselves.

### Exit codes

`flashpoint queue` and `flashpoint test` exit with the command's own code, whatever it is. What flashpoint has to say for itself has codes that nothing common uses, so an agent can tell the two apart:

| | |
|---|---|
| `84` | flashpoint failed: it could not reach its daemon, say |
| `85` | a mistake in the flags or in `flashpoint.toml` |
| `86` | **the run was cancelled,** so it says nothing about the command |
| `126`, `127` | the command can't be run, or there is none by that name, as in a shell |
| `128` + n | signal n ended the command, as in a shell: 137 for `kill -9` |
| anything else | the command's |

A program in between may replace them. `task` exits with 201 whenever a command fails; `task --exit-code` keeps the command's. The reason is also on stderr either way.

## Worktrees and the daemon

### Suspending a worktree

`flashpoint suspend` frees the memory and CPU of a stack nobody is using. It stops the worktree's processes and containers, and keeps everything else, so `flashpoint up` brings back the same stack:

| | `suspend` | `down` | `down --purge` |
|---|---|---|---|
| Processes and containers | stopped | stopped | removed |
| Data in its volumes | kept | kept | **removed** |
| Its name and ports | kept | freed | freed |
| In `ls`, the page and the dashboard | as suspended | no | no |
| `git worktree remove` | refused | allowed | allowed |

- **Other ways:** `Suspend` on the page at `http://localhost`, and `s` in the dashboard. Both resume it too. Other websites can't press that button, but a program that can reach the page can, containers and this machine's other users included. It can also cancel what is in a queue, and nothing else, and no data is lost.
- **Nothing else wakes it.** Its web addresses answer with a page that says it is suspended. Commands that need the stack, such as `reload` and `logs`, say so too and exit 4.
- **Restarting the daemon** leaves it suspended.
- **Its log** is still in `flashpoint logs --all`, until the daemon restarts.

### Removing a worktree

**A worktree with a stack can't be removed.** `flashpoint up` locks the worktree in git, exactly as `git worktree lock` does, and `flashpoint down` unlocks it. Until then, also while it is suspended, `git worktree remove`, even with `--force`, refuses and says what to do:

```
fatal: cannot remove a locked working tree, lock reason: flashpoint: demo-alpha has a stack; run flashpoint down in /src/shop.wt/demo-alpha first
```

So an agent brings its stack down before it removes its worktree. Notes:
- **How:** flashpoint writes git's lock file itself, without running git, and removes only locks it made. A worktree someone else locked keeps that lock.
- **Restarts:** the lock stays across daemon restarts, since the worktree is still registered.
- **Scope:** only linked worktrees are locked; the main checkout isn't removed this way.
- **Forcing:** `git worktree remove -f -f` still forces past it, as it does any lock.

**A removed worktree loses its stack anyway.** A lock doesn't stop `rm -rf` or `-f -f`, so the daemon also checks every 15 seconds that each worktree's directory is still there. After two misses in a row, it removes the whole stack (a directory that merely has no `flashpoint.toml`, as on an older commit, is left alone, and so is one on a disk that is not mounted):
- **Processes:** it stops the stack.
- **Containers:** it removes the compose containers, volumes and network by project name, with no compose file needed.
- **Registration:** it frees the ports, unlocks git's record of the worktree so `git worktree prune` can tidy it, and unregisters it.

`logs --all -f` and the dashboard say why. A worktree moved with `git worktree move -f -f` looks removed too: run `flashpoint up` in its new place, and it starts with fresh volumes.

**A worktree keeps its name while it is registered,** because its containers and data are stored under it: `flashpoint up --name other` is refused until you run `flashpoint down`. The new name then starts with fresh volumes. The old ones stay unless you add `--purge`.

### The daemon

It runs every worktree, two builds at a time (`--builds` or `$FLASHPOINT_BUILD_SLOTS`). It keeps its socket, its log (`daemon.log`) and its list of worktrees in `~/.local/state/flashpoint` (or `$XDG_STATE_HOME/flashpoint`, or `$FLASHPOINT_STATE_DIR`), private to you. What builds write to `$OUT` goes in your user cache directory, or `$FLASHPOINT_CACHE_DIR`. A restarted daemon brings back what was up, on the same ports. Only one runs, however many are started at once.

**In CI** the same commands bring a stack up for browser or API tests. On a GitHub Actions `ubuntu` runner, which has Docker:

```yaml
- run: go install github.com/danielloader/flashpoint/cmd/flashpoint@latest
- run: flashpoint up --name ci --wait --timeout 5m
- run: curl -f http://api.ci.localhost/healthz
- if: failure()
  run: flashpoint logs all -n 0
- if: always()
  run: flashpoint down --purge
```

## How it works

- **Build first, then restart.** The old build keeps serving while the new one compiles. The restart itself is stop, a bounded wait for the port, and start. While nothing runs at all, after a failed first build or a crash, flashpoint answers on the port with a `503` that carries the reason.
- **Probing is cheap and bounded.** Ready means the port accepts a connection. Once a component is ready it isn't probed again, which the tests assert. While idle, Traefik asks the daemon for its routes once a second, and every 15 seconds the daemon checks that the worktrees and the gateway are still there. CPU, memory and disk are measured only while something shows them.
- **Nothing is left behind.** Each component runs under a small shim in its own process group. When flashpoint exits, even by `kill -9`, the shim stops the whole group: npm, its shell and node.

**macOS tip:** macOS scans the first launch of each new binary, which adds 0.3–1s to each restart. To avoid it, enable your terminal app (and your editor) under System Settings → Privacy & Security → Developer Tools. If it isn't in that list, `sudo spctl developer-mode enable-terminal` adds Terminal.

## Compared with other tools

Each of these is a good tool. flashpoint is about running a whole project, once per worktree. Its restart is the same idea as theirs: stop the old process and start the new one, with a short gap. It is short because the build happens before the stop, which current air also does on macOS and Linux. The table reflects each project's README and source on 2026-12-30.

| | flashpoint | [air](https://github.com/air-verse/air) | [wgo](https://github.com/bokwoon95/wgo) | [gow](https://github.com/mitranim/gow) | [watchexec](https://github.com/watchexec/watchexec) |
|---|---|---|---|---|---|
| language | Go | Go | Go | Go | Rust |
| watch set | globs in `flashpoint.toml` | extensions, dirs and regexes in `.air.toml` | `-file`/`-dir` regexes (`.go` by default for `wgo run`) | `-w` dirs and `-e` extensions (default `go,mod`) | paths, extensions and filters; honours `.gitignore` |
| change batching | trailing debounce, 100 ms | fixed `delay` after the first event, then a flush ([engine.go]) | trailing debounce, 300 ms | none found | `--debounce`, 50 ms |
| old server during the build | keeps serving | keeps serving on macOS and Linux; stopped first on Windows ([engine.go]) | stopped, then rebuilt and rerun ([wgo_cmd.go]) | signalled, then `go run` again ([gow_cmd.go]) | not a build tool; `--restart` stops the command and runs it again |
| skips a byte-identical binary | yes | no | no | no | n/a |
| runs Vite beside the API | yes, as another component | no (`[[build.rules]]` run commands on change) | yes, `:: wgo …` runs parallel watchers | run several instances | one command per instance |
| browser reload | no (Vite reloads the front end) | `[proxy]` injects a script into HTML responses | no | no | no |
| children's process group | own group via a shim; cleaned up even if flashpoint is SIGKILLed | own group, and on Linux its descendants, signalled on stop ([util_linux.go]) | own group, SIGTERM on stop ([util_unix.go]) | looks up descendants instead of using a group ([gow_cmd.go]) | group (or session on macOS) by default; `--stdin-quit` exits when stdin closes |
| hostnames, containers, several worktrees | yes | no | no | no | no |
| UI | dashboard (tabs, filter, status, links), or log output | log output | log output | hotkeys in raw mode | `--interactive` keys |
| licence | MIT | GPL-3.0 | MIT | Unlicense | Apache-2.0 |

What happens to each tool's children when the tool itself is SIGKILLed is not documented for air, wgo, gow or watchexec, so the table does not claim it.

Choose air if you want one mature tool for any Go project with proxy-based live reload. Choose wgo or gow for something minimal. Choose watchexec for a general-purpose watcher in any language. It can also hold sockets across restarts with `--socket`, if you need zero refused connections.

[engine.go]: https://github.com/air-verse/air/blob/master/runner/engine.go
[util_linux.go]: https://github.com/air-verse/air/blob/master/runner/util_linux.go
[wgo_cmd.go]: https://github.com/bokwoon95/wgo/blob/main/wgo_cmd.go
[util_unix.go]: https://github.com/bokwoon95/wgo/blob/main/util_unix.go
[gow_cmd.go]: https://github.com/mitranim/gow/blob/master/gow_cmd.go

## Caveats

- **macOS and Linux only.** Docker Desktop on Linux and WSL haven't been tried.
- **Drain before exiting.** flashpoint stops the old build with SIGINT and waits for it. In Go, `http.Server.Serve` returns as soon as `Shutdown` begins, so a `main` that returns at that point cuts off requests still in flight. Wait for `Shutdown` to finish, as [`examples/basic`](examples/basic/main.go) does.
- **State held in memory is lost on each restart.**

## Upgrading from 0.5

The config is new, and flashpoint names the replacement for each old key it finds. In short: `[web] command` is `run`; ports are gone, as each component gets `$PORT`; `[[compose]]` is `compose = "…"`; and flags such as `--api-port`, `--no-web`, `--log-dir` and `--watch=false` are gone, with `flashpoint logs` in place of log files.

## Releasing

Push a `v*` tag. The Release workflow runs goreleaser, which publishes the archives and updates `Formula/flashpoint.rb` in [danielloader/homebrew-tap](https://github.com/danielloader/homebrew-tap). The tap step needs the `HOMEBREW_TAP_TOKEN` secret, and goreleaser skips that step when the secret is unset. Published assets are never replaced: every release is a new tag.

## Licence

[MIT](LICENSE). The page at `http://localhost` uses [Bootstrap](https://getbootstrap.com)'s stylesheet, also [MIT](internal/daemon/page/bootstrap.LICENSE), which is built into the binary: it needs no network.
