# cargoforge

The command-line tool for [CargoForge](https://cargoforge.dev): deploy a
`docker-compose.yml` from your terminal, follow its logs, open a shell in it.

```sh
curl -fsSL https://cargoforge.dev/install.sh | sh   # or, with Go 1.24+: go install github.com/cargoforge/cli/cmd/cargoforge@latest
cargoforge login
cd my-app && cargoforge up
```

`up` deploys the compose file in the folder (creating a project for it the
first time), waits until it's running, and prints its public addresses.

| Command | |
| --- | --- |
| `login` / `logout` / `whoami` | Sign in by approving a code in the dashboard (works over SSH) |
| `up [-f file] [--detach]` | Deploy, and wait for it |
| `validate [-f file] [--scan]` | Check the compose file without deploying (exits 1 if it wouldn't deploy); `--scan` lists each image's known vulnerabilities |
| `scan-gate [set critical\|high\|medium\|off]` | Block deploys whose images have known vulnerabilities, from a severity up |
| `provenance [VERSION] [--verify] [--sbom SERVICE]` | The signed record of what was built, and its package list (SBOM) |
| `identity [--aws-policy SERVICE --aws-account ID]` | What to trust at AWS, Google Cloud or Vault, so services sign in without a stored key |
| `image-signing set --require on [--key cosign.pub] [--trust postgres]` | Only run images built here, signed with your keys or trusted by name |
| `preview-data [set \| refresh]` | Give new pull request previews a masked copy of the project's data (`--copy`, `--mask`), or a seed command (`--seed`) |
| `dev [--detach]` / `dev down` / `dev cron NAME` | Run it on this machine, as on CargoForge, with your Docker or Podman or a built-in runtime |
| `dev logs [service] [-f]` / `dev ps` | The local app's logs (exited services too) and states, with any engine |
| `dev attach` | Back to a running local app's logs and file watching, after detaching |
| `dev stats [service] [--no-stream]` | Each local container's CPU, memory, network and disk use |
| `dev shell SERVICE` / `dev exec SERVICE CMD...` | A shell or one command in a local service (`--root`; `exec --new` in a fresh container) |
| `dev build [service]` / `dev restart [service]` | Rebuild and restart, or just restart, local services |
| `dev env pull` | Add the project's new env var names to the local env file |
| `dev --remote [--project NAME] [--no-logs]` | Run it in a sandbox on CargoForge and copy changed files into it (still rolling out) |
| `diff --local` | What differs between `dev` here and the live version (still rolling out) |
| `dev PROJECT [--fresh]` | Run a copy of a project that's on CargoForge, data included |
| `dev runtime [status\|stop\|delete\|resize]` | The built-in runtime's VM (`resize --memory GiB --cpus N`) |
| `status` | The current deployment and addresses |
| `logs [service] [-f] [--tail N]` | Logs; `-f` follows them live |
| `logs [service] --search TEXT [--since 2h] [--until TIME] [--limit N]` | Find text in the logs the project keeps, across versions |
| `metrics [service] [--since 1h]` | Requests, error rate, latency, CPU, memory and restarts of each service |
| `connect [LOCALPORT:]SERVICE:PORT... [-- COMMAND]` | Reach a service's port from this computer or CI job, public or not |
| `links [ls \| add PROJECT/SERVICE[:PORT] [--name NAME] \| rm NAME]` | Let this project reach a service in another of your projects, privately |
| `scale [SERVICE --min N --max N [--cpu PERCENT] [--memory PERCENT] [--requests N] \| SERVICE --off]` | Run more copies of a service while it's busy, fewer when it's quiet |
| `rollout [status \| on [--steps 10,50] [--minutes N] \| off \| promote \| rollback]` | Give a new version a share of the traffic first, and go back if its requests fail |
| `alerts [ls \| add METRIC --above N [--service NAME] [--over 5m] \| rm ID]` | Get an email and a webhook when a metric passes a number |
| `settings [show \| export]` | What the compose file sets in the project; `export` prints the block that would |
| `members [ls \| set EMAIL viewer\|deployer\|admin \| rm EMAIL]` | Let a teammate see, deploy or manage the project |
| `events [--since 7d] [--until TIME] [--project NAME] [--csv]` | What happened on the account and who did it |
| `modules [ls \| show MODULE \| publish FILE \| share NAME \| unshare NAME \| withdraw NAME@N \| expand [FILE]]` | Ready-made services with inputs for the compose file: CargoForge's, and your own |
| `runner [ls \| add NAME [--label LABEL] \| rm NAME \| start [--jobs N] [--allow-builds] [--once]]` | Run pipeline steps on your own machines |
| `log-settings [show \| set --days N]` | Keep the project's logs for some days (0 stops and deletes them) |
| `log-drains [ls \| add URL \| rm ID \| test ID]` | Send the project's logs to a log service |
| `second-region [show \| set REGION \| off \| return]` | The region a project moves to when its own is lost |
| `telemetry [status \| on \| off \| metrics [NAME] \| send URL \| test ID \| unsend ID]` | Take the traces, metrics and logs a project's apps send over OpenTelemetry, and pass them on |
| `traces [TRACE_ID] [--service NAME] [--errors] [--slower 500ms] [--since 1h]` | Find requests that were slow or failed, and see which part of them |
| `up --ttl 30m` | Deploy to a sandbox that deletes itself after that long (up to 1h); again extends it |
| `exec SERVICE CMD...` | Run a command in a sandbox's service; exits with its exit code |
| `extend 30m` / `end` | Give the sandbox more time, or delete it now |
| `deployments` / `rollback [VERSION]` | Recent versions; deploy an earlier one again |
| `shell [service] [--root]` | A shell in a running service |
| `shell --failed [NAME]` | A shell in a copy of what failed: a build step, cron run, one-off run, pipeline step or crashed service |
| `open [service]` | Open a service's address in the browser |
| `env ls` / `env set K=V` / `env unset K` | Environment variables (write-only values) |
| `cron ls` / `cron run NAME` / `cron logs NAME` | Cron jobs |
| `restart` / `stop` / `start` | The current deployment |
| `projects [NAME]` / `link [name]` | Your projects (or one project's status); which one this folder deploys to |
| `update [--check]` | Install the newest release, checked against its checksum |
| `completion bash\|zsh\|fish` | Tab completion script |

Every command but `login`, `logout`, `shell`, `dev`, `move` and `completion` takes `--json`: stdout then holds one JSON document (a failure has a `cli_error` object), and what's for a person goes to stderr. Exit codes are stable: 0 ok, 1 error, 2 usage, 3 not signed in, 4 not found, 5 the deployment failed, 6 stopped waiting, 7 CargoForge unavailable (retry), 130 cancelled; `exec`, `run` and `test` exit with the command's own code. See the [CLI docs](https://docs.cargoforge.dev/automate/cli/#scripting). `-p NAME` is short for `--project NAME`.
`--no-progress` (or `CARGOFORGE_NO_PROGRESS=1`) hides the line that shows what it's waiting for. Where it's rolled out, a deploy at a terminal draws a line per service with its step and a tick, like `docker compose up`; `CARGOFORGE_PROGRESS=plain` keeps the one line.

Full docs: https://docs.cargoforge.dev/automate/cli/

## How it works

- **`dev`** runs the compose file with the container engine already on the
  machine (it looks for `docker`, then `podman`, then `nerdctl`). It writes
  `.cargoforge/dev/compose.yml`, an override Compose reads after your file,
  that carries over CargoForge's default CPU and memory limits, leaves
  `x-cargoforge.schedule` services out (`dev cron NAME` runs one), runs one
  replica, and adds a rebuild watch to each service that builds, then runs
  `compose up` and `compose up --watch`. `cargoforge dev config` prints it.

- **`dev PROJECT`** takes a backup of the project, downloads it into
  `./PROJECT`, and runs it there; the backup restores each volume into an
  empty local one on the first start. A later `dev PROJECT` reuses the copy
  (`--fresh` takes a new backup).
- **The built-in runtime**: with no engine running, `dev` offers to run the
  app in a Linux VM it manages with [Lima](https://lima-vm.io) (macOS and
  Linux). It downloads Lima once, at a pinned version checked against its
  SHA-256, into `~/.cargoforge`, and runs `docker compose` inside the VM,
  which shares your home folder and forwards published ports to localhost.
- **Sign-in** is a device code: `cargoforge login` shows a code and a link,
  you approve it in the dashboard, and the CLI collects a token. It's stored
  in your user config folder (`~/.config/cargoforge/credentials.json`),
  readable by you only, and shows up under API Keys in the dashboard, where
  you can sign it out. In CI, set `CARGOFORGE_TOKEN` to an API key instead.
- **The folder's project** is in `.cargoforge/project.json`. It's not a
  secret; commit it so your team deploys to the same project. A sandbox from
  `up --ttl` goes in `.cargoforge/sandbox.json` (git-ignored), and other
  commands use it until it's gone.
- **env_file, secrets and configs**: the files your compose file names are
  sent with it (64 KB each), since the server can't read your disk.
- **`build:`** (Cargo plan): the CLI uploads only what the builds need: each
  build context minus what its `.dockerignore` excludes, the Dockerfiles, and
  the compose file and the files it names. It's built on your project's
  server in an isolated builder, like a push from a connected repo.

## Development

```sh
go test ./...
go build -o cargoforge ./cmd/cargoforge
CARGOFORGE_API_URL=http://localhost:8000 ./cargoforge login
```

Releases: a tag like `v1.2.3` (the version in `VERSION`) makes the release
workflow build every platform with GoReleaser. They're published from
CargoForge's main repository, so changes made here directly are replaced.

## License

MIT. See [LICENSE](LICENSE).
