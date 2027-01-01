# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/)
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Prometheus now shows Docker's reclaimable disk space by object type on Docker API v1.52 and later. Each agent caches the result for 60 seconds.
- Set `PORTWING_OTLP_METRICS_ENDPOINT` to send agent metrics to an OpenTelemetry collector over HTTPS in Standard or Edge mode.
- Drydock now gets each container's network names, and which container's network it shares if it uses `network_mode: container:`. Attaching or detaching a network shows up at the next poll.

### Changed

- When a container turns unhealthy or recovers, Drydock now hears about it within a few seconds instead of at the next poll, which could be 5 minutes away. This works in Standard and Edge mode.
- The verification guide now shows how to check immutable GitHub releases and downloaded files.

### Fixed

- Edge retries the full inventory sync if Docker is unavailable during reconnect. The first poll reuses unchanged container inspections. A stalled disk sample no longer holds up the tunnel or its keepalives.
- Standard mode drops stalled Drydock event streams after four seconds per write. The generic event stream releases its subscription when a flush fails.
- Docker log errors no longer show up as container output. Buffered Drydock follow requests report incomplete log frames.
- Prometheus now gets Podman health from container inspection when the list leaves it out.
- Compose `ps` keeps warnings in `stderr` so callers can parse the JSON in `output`.
- The health check accepts IPv6 addresses with an interface name such as `fe80::1%en0`.

- Copying the Quick start command no longer includes the shell prompt. On mobile, Escape closes the docs version picker first and leaves the navigation drawer open. The terminal demo announces when playback finishes.
- Large container inventory updates now wait for space on the Edge connection. In Standard mode, a slow SSE client catches up with missed removals and a fresh snapshot as soon as its queue drains.
- Container log requests can now leave out stdout or stderr. Set `stdout=false` or `stderr=false` on the HTTP log routes, or `stdout` or `stderr` to `false` in `dd:container_log_request`. Both streams always came back before.
- A follow request for container logs now gets its response headers right away. It used to wait for the first log line.
- When Edge mode can't open its WebSocket, the error now names the HTTP status and says what to check, such as a login page or proxy in front of Drydock.
- When recovery can't put back a file that a cut-off restore had moved aside, the error that says why now includes the operation ID (`op=`), and Portwing no longer follows it with a "partly rolled back" line.

## [v1.12.0] - 2026-12-30

### Upgrade notes

- **Delete no longer removes containers.** Delete in Drydock used to force-remove the running container on a Portwing host. `DELETE /api/containers/{id}` and `dd:container_delete_request` now check the ID and succeed without calling Docker. A script that used them to remove containers still gets a success, but the container keeps running, and the HTTP route doesn't return 404, 409 or 500 anymore. Both calls were documented as removal, so this is an exception to the stability policy. It's made because the old behavior destroyed running containers. If you relied on removal, send `DELETE /containers/{id}?force=true` through the Docker API proxy instead (a `request` frame in Edge mode).
- **The bundled Sockguard presets are stricter.** They now refuse to create a container that uses `systempaths=unconfined` or its own list of masked or read-only paths, so Drydock can't update one through them.

### Added

- The Standard HTTPS listener now offers the `X25519MLKEM768` hybrid post-quantum key exchange, alongside X25519 and P-256. It helps protect recorded traffic from being decrypted later by a quantum computer. It needs TLS 1.3 and a client that supports it, and it doesn't change the certificate or request signature algorithms.

### Changed

- Examples and integration CI now pin Sockguard 3.6.1, which has security fixes, and the bundled presets match that release. Sockguard has retired the 3.5.x line. If you run your own Sockguard config, read the [v3.6 upgrade notes](https://getsockguard.com/docs/migration#upgrading-to-v36) before you upgrade.
- The website and docs footers now say what PostHog analytics records.
- The website serves the current docs as one plain Markdown file at `/llms-full.txt`, for AI agents that can't load the HTML pages. `llms.txt` now lists every docs page.

### Fixed

- In Edge mode, the startup errors for a leftover `TOKEN_HASH` and for a missing key now say what to set. They used to ask for `TOKEN` or `AUTHORIZED_KEYS`, which Edge mode doesn't use. The same configurations are accepted and refused as before.
- The docs, README and website are corrected. Some commands didn't work as written (the audit export and secret file examples), and several claims about authentication, Edge enrollment, MCP credentials, compatibility and competitor support were wrong or out of date.
- When recovery can't start restoring an interrupted update, the error that says why now includes the operation ID (`op=`). Portwing doesn't follow it with a "partly rolled back" line anymore, since it didn't roll anything back.
- On Linux, a process that's already dead (state `X` or `x`) no longer counts as a running member of a Compose process group.

## [v1.11.0] - 2026-12-25

### Upgrade notes

- **Compose file keys.** A request is refused if two `files` keys differ only in case or Unicode normalization (`a.txt` and `A.txt`), if a file is named like another key's directory (`dir` and `DIR/y`), or if a key has a path segment that starts with `.portwing-`. 1.10.0 didn't check for any of these. On a case-insensitive volume, two names that differ only in case could silently overwrite each other, and a file and directory clash made the update fail part-way. A `.portwing-` name could collide with one of the agent's own files. Rename the file, and any reference to it in your compose file.
- **Interrupted updates.** If an update was interrupted and the compose input guard can't check the stack, the stack is now held and compose operations on it are refused. That happens when a file can't be read, the check fails or takes over 30 seconds, or `COMPOSE_SANDBOX=required` and there's no sandbox. Stacks in a directory above or below it are held too. The log names the stack, and the next line has the operation ID (`op=`). Fix the cause, then send another compose operation for that stack or restart. For the sandbox case, make the sandbox available or change `COMPOSE_SANDBOX`, then restart. If you can't fix the cause, move `STATE_DIR/compose-txn/<operation ID>` out of `compose-txn/`. That releases the stack with the new files in place, and the directory still has the previous ones. If the guard refuses the new files, the previous ones are restored.
- **Downgrading to 1.10.0.** There's nothing to do unless an update was interrupted or Portwing kept a copy of a saved file. In that case follow [Downgrading to v1.10](https://portwing.codeswhat.com/docs/configuration#downgrading-to-v110) before you start 1.10.0.

### Added

- A fuzz target now covers the names Portwing gives a file it moves aside while undoing an update.
- A fuzz target now covers reading the stack name from a kept Compose update's journal, including a journal that is a symlink, a directory, a FIFO or missing. It runs in every fuzz tier and in ClusterFuzzLite.

### Changed

- The homepage opens with what Portwing does, puts the demo and topology before the install steps, and lists every capability at once with links to its docs.

### Fixed

- A compose request now refuses two file keys that differ only in case or Unicode normalization (`a.txt` and `A.txt`), and a file named like another key's directory (`dir` and `DIR/y`). On APFS and NTFS those are the same path, so the later of two files silently replaced the earlier one, and a file and directory clash failed part-way through the update. A key that matches `.env.drydock` in any case is refused too when `envVars` or `clearEnvFile` is set. The check applies on case-sensitive volumes too. Two files in one directory (`dir/x` and `DIR/y`) still pass, and files keep the spelling you send.
- A compose request now refuses a file key with a path segment that starts with `.portwing-`, in any case. The agent uses those names for its own temporary files while it updates a stack, so an upload could collide with one. `.portwing` and `a.portwing-x` are still accepted.
- When Portwing prunes the backups it kept from interrupted Compose updates, one stack can no longer push out another stack's only copy. Past 16 directories or 512 MiB, the oldest used to go whichever stack it belonged to. Now a stack's own older directories go first, and a stack's newest goes only when every stack is down to one. The same name in two stacks directories is two stacks, and a directory whose stack can't be worked out counts as its own. Both limits still hold, and the one just kept is never removed.
- Recovery of an interrupted compose update keeps the new files only when the compose input guard accepts them, and restores the previous ones when it refuses. When it can't tell (a file it can't read, a load that failed or ran past 30 seconds, or no sandbox while `COMPOSE_SANDBOX=required`), it changes nothing, holds the stack and tries again at the next start or operation.
- Recovery leaves a stack alone, and names the files, when what is on disk is a mix the interrupted update couldn't have left. A rollback that stopped part-way is still finished, including one 1.10.0 left.
- A compose rollback that can't record that it has started now restores the files at once instead of leaving them for the next operation or restart. The exception is an update that may already be recorded as finished, which still waits for recovery.
- A file saved while an update is being undone is no longer overwritten or deleted. It's moved to `STATE_DIR/compose-txn-retained`, out of reach of the stack's build context, and a warning names it. If it can't be moved there, for example because the agent isn't allowed to open it, it stays in the stack beside the restored file and the warning names it. Past 256 files or 256 MiB for one update, the warning gives a count instead of names. If the copy fails, for example on a full disk, the stack is held until a retry works.
- With no state directory, backups that have to be kept stay in the temporary directory and the log gives the path.
- With the sandbox on, a long refusal from the compose input guard, or one with a line break in a name from your compose file, is now reported with its reason, cut to fit. It used to come back as a generic load failure.
- Site analytics no longer count choosing an install tab as an install click. Clicking a tab sends `install_tab`, and `install_quick`, `install_secure` and `install_native` are sent only when text is copied from that tab's command block. Moving between tabs with the arrow, Home and End keys sends nothing.
- A long Compose launch error is no longer cut in the middle of a multi-byte character.

## [v1.10.0] - 2026-12-25

### Upgrade notes

Check these before upgrading from v1.9. The first five are security fixes that refuse things v1.9 accepted, or take things away from Compose, under the exception in [STABILITY.md](STABILITY.md). So is the `/libpod` refusal.

- **Compose file references.** `up` and `pull` are refused for a stack that references a file outside its own directory (`env_file`, `label_file`, `build.context`, secrets, configs, `include`, `extends` and other file references), uses a remote `include` or `extends`, a `provider` service or a local `cache_from` or `cache_to`, doesn't load, is over 8 MiB, or has no compose file of its own (Compose used to search parent directories). Services behind an inactive profile are checked too, and so are files named by the agent's own `COMPOSE_FILE` and `COMPOSE_ENV_FILES`. Bind mount sources aren't checked. Move the files into the stack directory. On a stack refused for its files, `down`, `stop`, `start`, `restart`, `ps` and `logs` still work by its project labels while its containers exist, if the request sends no files, env vars, registry credentials or `removeVolumes`.
- **The stacks directory as a stack.** A stack whose directory is `STACKS_DIR` itself is now refused for every operation, `down` included. Before upgrading, take that stack down and move it into its own subdirectory.
- **Compose sandbox, on by default.** With `COMPOSE_SANDBOX=auto` on Linux 5.13 or later with Landlock enabled, Compose can't run Docker credential helpers, doesn't see `proxies`, contexts or custom buildx builders from your Docker config, and can't read files outside the stack directory, such as SSH keys. Use a `registryAuth` login or an `auths` entry for private registries. A sandboxed operation needs a writable temp directory, so a `read_only` container needs a tmpfs at `/tmp`, as the examples have. In `auto` and `required` the temp directory must also be outside `STACKS_DIR`, even without Landlock; set `TMPDIR` if it isn't. `COMPOSE_SANDBOX=off` turns the sandbox off, and `required` needs Linux 6.2 or later. `/_portwing/info` shows whether it's active under `compose.sandbox`.
- **SSH agent.** Compose no longer gets `SSH_AUTH_SOCK`, in any sandbox mode. Set `COMPOSE_SSH_AGENT=allow` if a build forwards your SSH agent.
- **Docker executables and config.** Compose is refused when `docker`, Compose, Buildx, the Docker config directory or a plugin directory is under `STACKS_DIR`, when `cliPluginsExtraDirs` has a relative entry, or when `config.json` exists but can't be read or isn't valid JSON. Move them outside `STACKS_DIR` and use absolute paths in `cliPluginsExtraDirs`.
- **Compose update journal.** This one is for reliability. Updates that change files now keep a journal in `compose-txn/` under `STATE_DIR`, and an interrupted update that can't be settled safely is kept in `compose-txn-retained/`. The state directory and `STACKS_DIR` can't contain each other: `STACKS_DIR=/data` with the default `/data/credentials` refuses updates that change files. If you set `STATE_DIR` or `KEY_ROTATION_DIR`, it has to be writable and support directory sync, or those updates are refused. Without a usable default, as on a bare deb or rpm install, backups go to the temp directory and an interrupted update isn't recovered. An update is limited to 2048 changed files, 64 MiB per replaced file and 256 MiB of backups. v1.9 doesn't read the journal, so don't downgrade while an update is interrupted.
- **Podman.** Native `/libpod` requests now get `403`. Use the Docker-compatible routes instead. With `DOCKER_SOCKET` unset and no Docker socket at startup, the agent can now pick a Podman socket instead of falling back to `/var/run/docker.sock`. Set `DOCKER_SOCKET` on a host with both engines, or where the agent can start before Docker.
- **Audit.** In Standard mode, a request refused by `DISABLE_EXEC`, `DISABLE_COMPOSE` or key rotation now has one `api_request` record, and it says `denied`. v1.9 also wrote an `allowed` one with status 403. A disabled exec start still has its own `denied` `exec_start` record too, and a disabled compose request a `denied` `compose_op`. Update any alert or count that relies on the old `allowed` record.
- **New variables.** `COMPOSE_SANDBOX`, `COMPOSE_SSH_AGENT` and `COMPOSE_VERSION_CHECK`. An invalid value stops startup. No variable was renamed or removed.

### Added

- Portwing now finds a Podman socket when `DOCKER_SOCKET` is unset and none of the Docker socket paths exist. The candidates are `/run/podman/podman.sock`, then `$XDG_RUNTIME_DIR/podman/podman.sock` (only when that variable is set and absolute), then `/run/user/<uid>/podman/podman.sock`; a root agent checks only the first. The first one that accepts a connection wins, and if none does Portwing takes the first that passes the ownership check below. If any Docker path exists, Portwing uses it without trying to connect and never looks at Podman; the same goes for a system path it can't inspect. Detection runs once at startup, and a Docker socket that hasn't been created by then doesn't count, so set `DOCKER_SOCKET` on a host with both engines. A Podman socket has to belong to the agent's own user (or root, for the rootful one), in directories other users can't swap files in, and Portwing logs the path when it picks one. The proxy still serves only the Docker-compatible API. Where the drydock adapter takes a `die` exit code from the event's attributes, it reads Podman's `containerExitCode` when `exitCode` is missing. A fake-Podman contract test covers version negotiation, inventory, events and the proxy. Compose and the Landlock sandbox are untested on Podman, and `/system/df` lacks the usage summaries newer Docker versions add. See [Podman](https://portwing.codeswhat.com/docs/configuration#podman).
- Six more fuzz targets cover inputs that come from outside the agent. One feeds arbitrary bytes as an HTTP proxy's reply to the Edge CONNECT request and checks that the read stays bounded, that a plain complete `200` head is accepted, that only a `200` status line closed by a blank line with no data after it is accepted, that a refusal is one of the fixed error texts so nothing the proxy reflected of the credentials reaches it, and that the `Proxy-Authorization` header holds exactly the base64 of `user:password`. One decodes arbitrary bytes as the Docker `/events` body and checks that it fails exactly when an independent decode does, delivers only allowed container events once per dedupe key, marks `replayed` only on a since-backfill of an older event, and leaves a resume cursor that `FormatEventsSince` renders and a reader recovers. One checks the registry-name helpers behind compose registry login: names, host spellings and `DOCKER_AUTH_CONFIG` filtering match a reference written in the test, and two registries never match each other's config entries. One writes arbitrary bytes as the persisted agent ID file and checks that only a valid ID in the first 66 bytes loads, that anything else is a hard error, and that the file is never rewritten. One drives the audit export handler with arbitrary raw queries and checks that a bad `limit` or cursor is refused, that a `200` holds exactly the records after the cursor up to the limit, and that the same request gets the same answer. One feeds arbitrary text to the enrollment code check and checks that an accepted code is the trimmed input, 20 to 128 bytes of `[A-Za-z0-9_-]`, and that a rejection yields no partial code and one of two fixed error messages. They run in every fuzz tier and in ClusterFuzzLite.
- Two more fuzz targets cover parsers that had none. One feeds arbitrary bytes to the PEM decoder behind the Edge private key and the Edge rotation credentials and checks that a rejection returns no key and an error at most a few times the size of the input, that an accepted key is full-size, signs and verifies and re-encodes to the same key, that junk around a valid block doesn't lose it and that the same DER under any other PEM type, or cut short, is refused. The other reads arbitrary bytes as a `/proc/<pid>/stat` line, as the Compose build's process-group check does, and checks the state and group against the documented layout, against the sandbox check's separate parser on ASCII input, and that a line built around any `comm` returns what it was built with. They run in every fuzz tier and in ClusterFuzzLite.
- A fuzz target now checks the Compose stack lock fold against the full NFC, case fold and NFC again, that a fold is stable when folded again, that an ASCII path folds to its lowercase, and that the NFC and NFD spellings of a path take the same lock. It runs in every fuzz tier and in ClusterFuzzLite.
- Two fuzz targets check the libpod refusal and the API version strip against plain regexp references, and a table test pins that the Edge path check agrees with the HTTP proxy on the same request targets.
- `COMPOSE_VERSION_CHECK=warn|require` (default `warn`) checks the host Compose's compose-go version, read from the binary's Go build info without running it (from the plugin the docker CLI would load, and again whenever that file changes), against the v2.17.x the compose input guard is tested with. The version parse reads only ASCII, so a version string with U+017F or U+212A after the number isn't taken for a letter suffix. `warn` logs both versions at startup; `require` refuses compose operations outside that range or when the version is unknown. `/_portwing/info` reports them under `compose`.
- A fuzz target now drives the `container_logs` log tail decoder with arbitrary multiplexed and raw streams. It checks against an independent reference model built from the decoded frames that the kept lines are the newest ones in order, that no line, line count or total size exceeds its bound, that `truncated` is set exactly when a line was dropped or cut, and that only a short frame header or payload produces an error. It runs in every fuzz tier and in ClusterFuzzLite.
- Eleven more fuzz targets cover the shared Docker route parser and resource route matcher, the Compose guard loader's request and response, the sandbox launch policy, the label-mode project name, the update journal's recovery, the scratch owner record, the process start time and group state parsers and the Compose version parser. They run in every fuzz tier and in ClusterFuzzLite.
- `down`, `stop`, `start`, `restart`, `ps` and `logs` work by project label on a stack the compose input guard refuses, so a stack with an `env_file` outside its directory (which an earlier Portwing accepted) can be stopped, inspected and removed. The agent runs Compose with only `-p <project>` and no `-f`, `--project-directory` or `--env-file`, from an empty private directory, with `COMPOSE_FILE`, `COMPOSE_PATH_SEPARATOR`, `COMPOSE_ENV_FILES`, `COMPOSE_PROFILES` and `COMPOSE_PROJECT_NAME` removed from its environment and the default `.env` switched off. Compose then rebuilds the project from container, network and volume labels and opens none of the stack's files, which was checked on the pinned Compose build with a compose file that doesn't parse. The project is the one on the containers whose `com.docker.compose.project.working_dir` label is the stack directory, so a custom top-level `name:` is found from the labels. It's refused when those containers span more than one project, or when any container in the chosen project belongs to a different directory. With no containers of the stack the request is refused rather than run under a name derived from the directory, which for a stack deployed under a top-level `name:` is the wrong project. `down` with `removeVolumes` is refused in label mode, because a project name can be shared by two stack directories and the container check can't see the other stack's remaining volumes. `up` and `pull` stay refused, and so does any request that carries `files`, `envVars`, `clearEnvFile` or `registryAuth`. The request goes through the same trust, sandbox, lock and pin checks and logs a warning. A refusal about the agent's executable, the sandbox or the stack directory itself doesn't fall back. Once Compose has started, the operation is audited with reason `label_mode` (a cancelled one too) and the output starts with a line saying the guard was bypassed (`ps` output is left as JSON); if it never starts, the response is a plain error. `post_start` and `pre_stop` hooks don't run by project label, which was checked with Compose 5.8.1 on `stop`, `start`, `restart` and `down`.

### Changed

- Examples and integration CI now pin Sockguard 3.5.12. The bundled presets match that release.

- The bundled Docker Compose build moves to containerd 2.4.3 and OpenTelemetry 1.48.0.

- `portwing --help` lines up its command column, and the two `keygen` header lines on stderr are reworded without dashes. Scripts that match the old `keygen` wording need updating; stdout is unchanged.

- The competitive landscape page no longer narrates its earlier Portainer image-size comparison, which was unsupported and mixed image size with binary size. The page makes no runtime size or performance ranking.

- The Host and Origin allowlist parsing, the lazily built container collector and the admission guard now live in one `internal/ops` package that Standard and Edge both use, so a hardening change reaches both listeners. The guard moved out of `internal/audit`. Behavior is unchanged.
- Docker request paths are now parsed once into a shared route value (query cut, percent-decoded, version stripped, split into resource, name and action), and the exec gate, readonly allowlist, env redaction, request deadlines and streaming classification all read it instead of each normalising the raw path. Routing behavior is unchanged.
- Edge mode uses one audit writer per handler for Docker API and Compose outcomes and records the outcome before enqueueing the reply. Records keep the dispatching session’s key ID and the same request fields, including the record for an undecodable Compose request. Raw exec admission remains a separate event.
- Exec start over the Edge tunnel and the Standard-mode exec and attach proxy now share one Docker upgrade handshake in `internal/docker`, so the deadline-bounded write and 101 read live in one place. Behavior is unchanged.

### Fixed

- A `registryAuth.server` that is only white space, such as a no-break space, is refused instead of running `docker login` with an empty server.
- A registry key in the Docker config with a space after the scheme or before the path, such as `https:// ghcr.io`, is now read as that registry, so a compose request's login replaces it instead of leaving it beside its own. Request values with spaces were already refused.
- A request Portwing refuses in Standard mode no longer gets a second `allowed` audit record. It has one `api_request` record that says `denied` with the reason, status 403, the caller and the duration. This covers authenticated requests refused by `DISABLE_EXEC`, `DISABLE_COMPOSE` or key rotation (new reason `rotation_forbidden`), so anything that counted two records per refusal will now see one. The in-memory buffer no longer folds or budgets a shared-credential refusal like a pre-auth denial.
- Podman's `GET /containers/{id}/top` is now treated as a streaming request when `stream` is anything but empty, `0`, `no`, `false` or `none`, so it takes a stream slot and isn't cut off by the request timeout.
- A container stats request such as `stream=false&Stream=true`, which Podman streams, now takes a stream slot. Portwing only reads stats as a single response when `stream` is there and every `stream` value is false.
- Drydock `die` events now take their exit code from the engine's inspect response instead of the event attributes, where a container label named `exitCode` could win. The attribute is still used when the container is already gone or running again, when inspect fails, takes more than 3 seconds or describes a later run, or when the event is a backfilled one. A `die` is sent once its inspect has finished and later events wait behind it, so order is unchanged. On shutdown the agent gives queued events up to 4 seconds to be inspected and delivered.
- A relative `DOCKER_SOCKET` is now resolved against the agent's working directory at startup, so Compose and its sandbox use the same socket as the agent. Compose used to look for it in the stack directory.
- Edge uploads reset the idle timer when a chunk adds decoded bytes. Empty chunks leave the timer running.
- A volume or network named `logs`, `events`, `stats` or `attach` no longer loses its request deadline. Streaming is now decided from the daemon's real streaming routes (resource and action) instead of a path suffix, so `GET /volumes/logs` is an ordinary inspect call again.
- The audit ring, the export and the file sink now hold the same value for a capped field. The sink escaped line breaks after the cap, so a field with an LF or CR came out a byte or more over its cap there while the ring and export kept the raw break. Fields are now escaped first and then capped, with the escape bytes counted, so no value goes over its cap. The cut never splits a `\n` or `\r` pair or a UTF-8 rune, and `[truncated]` stays inside the cap. A ring or export field that held a raw line break now shows `\n` or `\r` instead.
- A compose update's file changes are now journaled under `STATE_DIR/compose-txn`, so a crash between renames no longer leaves a mixed stack revision: the next start restores the previous files and clears leftover temp files. A registry login failure now rolls the new files back instead of leaving them in place. The journal and backups are synced before the update is committed or rolled back, bounded in size, and kept per stack directory, so a stack whose rollback couldn't finish takes no further compose operation until it has. With no state directory configured the backups go to a temporary directory and a crash isn't recovered, and a `STATE_DIR` (or `KEY_ROTATION_DIR`) you set that can't be made durable refuses the update instead of falling back to it. The default `/data/credentials` is probed once at startup: when it can't hold the journal, as on a bare binary install with no `/data` volume, the agent logs one warning and uses the temporary directory, so compose updates keep working. A startup scan that couldn't list the transaction directory holds every stack until a rescan can, and a journal's applying marker is made durable before a recovery restores anything. The new files only become the stack's revision once Compose has started (under the Compose sandbox, once the launcher is about to exec it, which it marks on a status descriptor), so a launcher that fails its setup or dies before the mark rolls the update back (one killed between the mark and the exec is still treated as started), and a crash after the start but before that is recorded is settled at the next start for the whole stack, even though Compose may already have been started (see the rule below). The journal records a SHA-256 of what the update writes to each file, and recovery decides for the whole stack before it touches a file. If any file holds neither that content nor the original (another writer changed the stack after the interrupted update), it restores nothing, logs one warning naming the stack, how many files changed and a bounded sample of them, and moves the journal and its backups to `STATE_DIR/compose-txn-retained/<operation id>` (at most 16 and 512 MiB of files, the oldest removed first and the one just kept never, ordered by a marker in each) instead of deleting them, since they can be the only copy of a file the update replaced. A retained directory with no `retained.json` is skipped and never touched. One whose marker can't be read or isn't valid stops retention and pruning and is logged as an error, and an interrupted update that needs retaining stays pending: its stack, and the stacks above and below it, refuse every compose operation with the interrupted-update error until the marker is repaired or the directory removed with the agent stopped (the configuration docs say how). A `.prune-<operation id>` directory left by an interrupted removal is finished at the next startup or retention. The journal records each file's length too, so recovery counts a file of any other length as changed without hashing it, which keeps a restart from reading large files someone else wrote. Permission bits only decide when the update rewrote a file with the bytes it already had: the mode the filesystem gave the new file (journaled before the first rename, so a filesystem that ignores `chmod` is fine) then tells the two apart, and a mode that is neither counts as changed. Once the backups are counted, one that isn't the length it was made at is never used, and leaves the journal pending. With the backups counted, a file recovery can't read for a reason that doesn't say what it holds (an I/O or memory error) leaves the journal pending to be retried, instead of counting as changed. If every file holds that content (the crash came after the last rename, or the same revision was deployed again), it keeps them and logs that the containers may need a redeploy. Otherwise, a crash between renames, it restores every file still holding that content. The journal is retired in the other two cases. A damaged journal, one whose temp or backup names aren't the agent's own, that lists a file twice, that counts only some of its changes as backed up, that plans a removal of anything but `.env.drydock` or that no longer names every backup beside it, is refused with an error in the log that names its stack (one that isn't valid JSON is logged by its operation id) and left in `compose-txn` with its backups, and the stack's files stay as they are. The journal also ends with a SHA-256 of itself, and one whose checksum is missing or doesn't match is refused the same way and logged by its operation id, so damage that still reads as a journal isn't acted on. One that counts no backups while a file no longer matches the backup beside it, or can't be checked against it on two tries, restores nothing either and is moved to `compose-txn-retained`, which frees the stack once the move succeeds. A live rollback records itself in the journal before it restores a file, so recovery finishes an interrupted rollback instead of keeping the update, still restoring nothing when another writer changed the stack. An update is bounded to 2048 changed files, 2048 created directories and a 4 MiB journal, with up to 64 MiB per replaced file and 256 MiB in all backed up, and an update over a limit is refused before any file changes.
- A compose request is now refused with `success: false` when a stack file path or the stack directory (`stackDir`, or `stackName` without one) has a path component over 255 bytes (`NAME_MAX`), counted in bytes, so a multibyte name hits it sooner. An over-long file path used to pass validation and fail with `ENAMETOOLONG` when the file was written, and an over-long stack directory got a generic "not accessible" error.
- A compose request whose file path climbs out of the stack directory and back in (`../app/a.txt` in stack `app`) is now judged by where it lands. A key that lands on the stack directory itself (`../app`) is refused like `.` is, with `success: false`, and `../app/a.txt` counts as the same file as `a.txt` for the duplicate, `clearEnvFile` and file-versus-directory checks. Before, validation compared the spellings, so such a request passed and failed at write time with `file exists`. No spelling could write outside the stack directory.

### Security

- The proxy refuses Podman's native libpod API; only the Docker-compatible API is served. A request whose first path segment after an optional version prefix is `libpod` (any letter case, any version such as `/v5.0.0/libpod/`) gets `403` with `code: "unsupported_api"` (an `error` frame with the same code over the Edge connection) and is audited as denied with reason `unsupported_api`, before the exec and stream checks, which only recognise Docker routes. So is a path with an empty, `.` or `..` segment that has `libpod` as any segment, since backends clean such paths differently. In Standard mode a `readonly` key is turned away by its role first, with `role_forbidden`. The one version strip every check shares now takes Podman's version shape (a digit, then letters, digits, dots and hyphens, as in `/v5.0.0-dev/`, `/v4.0.0-rc1/`, `/v1a/` and `/v5-x/`) as well as Docker's `v[0-9.]+`, so `DISABLE_EXEC`, the exec and stream limits and the key roles treat a path spelled that way like any other versioned path.
- Compose refuses to run on an executable or config it can't vouch for. A relative `cliPluginsExtraDirs` entry, a `config.json` that can't be read, or a Docker config dir that can't be resolved (no `DOCKER_CONFIG`, and a relative `HOME` with no account home) refuse Compose before any docker process starts, in every sandbox mode; `COMPOSE_SANDBOX=auto` still falls back to no sandbox on a host without Landlock once those checks pass. The agent pins one absolute `docker` path and its file identity at startup and runs registry login, the version probes and unsandboxed Compose through it. When the file changes, as it does on a package upgrade, the next operation resolves docker again, re-pins it and logs the old and new identity, as long as the new one is absolute, outside STACKS_DIR and any stack-writable component, and a regular executable; otherwise Compose is refused. Each launch checks the identity the operation decided on, so a swap after that decision refuses. Every child gets the one trusted absolute `DOCKER_CONFIG`, and `config.json` plus its link chain must stay out of STACKS_DIR. A plugin candidate is skipped only when it's absent, as Docker does, so a path through a file makes the plugin lookup unknown. The in-process input guard reads the stack through the pinned directory (`/proc/self/fd/N` on Linux), and every sandbox mode checks the pinned directory again after the guard. The scratch-root overlap check compares backing directories by device and inode as well as paths and refuses a scratch path that runs through STACKS_DIR, and a registry request's temporary config goes under that verified scratch root. The sandbox launcher builds the execute rule for Compose, docker and buildx from descriptors the agent verified.
- The Compose input guard's own project loading now runs under the Landlock sandbox when it's active. The load runs in a confined child (`portwing compose-load`, started through the `compose-exec` launcher with read access to the stack directory only, no writes and no sockets), the agent checks the plan it returns before using it, and the kernel denies the open itself. With the sandbox off or unavailable the guard loads in the agent.
- Compose runs under a Landlock filesystem sandbox on Linux 5.13+ when available. `COMPOSE_SANDBOX=auto|required|off` (default `auto`) controls it: `auto` sandboxes when it can and logs one startup warning when it can't, `required` refuses compose operations when it can't (it needs Landlock ABI 3, kernel 6.2, because ABI 1 and 2 can't confine truncate; `auto` runs there and reports `partial`), and `off` skips it. Script wrappers make the sandbox unavailable. The launcher closes every inherited descriptor, grants the stack directory (read and write, with no execute and no device nodes) from a descriptor opened through `STACKS_DIR`, and grants executables, interpreters and libraries as files rather than directories; Compose gets a minimal per-operation Docker config. `COMPOSE_SSH_AGENT=allow|deny` (default `deny`) decides whether Compose keeps `SSH_AUTH_SOCK`, with the sandbox on, off or unavailable. The stack directory is pinned before the input guard runs, and an executable, plugin directory or Docker config under `STACKS_DIR` refuses compose operations in every mode. A scratch root that overlaps `STACKS_DIR` refuses them under `auto` and `required`, and under `off` refuses requests that send `registryAuth`, plus updates that change files when their backups fall back to the temp directory. The scratch directory can't execute files or hold device nodes. Inside the sandbox, Docker credential helpers can't run, only `auths`, `credsStore` and `credHelpers` are carried over from the Docker config (so no `proxies` or contexts), and builders made with `docker buildx create` aren't visible. The launcher reports a setup or exec failure on a status pipe, and the update's journal commits only once the launcher has marked that it's about to exec Compose. The state is in `/_portwing/info` under `compose.sandbox`.
- Compose requests now refuse a stack whose Compose model declares a file reference outside its stack directory. Compose reads those files with the agent's own filesystem access, past Sockguard, so an `env_file` under the agent's credentials directory or `build.context: /` could pull agent-local files into a container. The check loads the project with compose-go, the library the bundled Compose CLI is built on, over the same files, env files, environment, project name and profiles the CLI gets, then checks the merged model: `env_file`, `label_file`, `build.context`, a local `build.dockerfile`, `additional_contexts` and `ssh` key paths (each comma-separated member, and a remote primary context doesn't skip them), `cwd://` and `oci-layout://` contexts as local paths, a `cwd://` Dockerfile under a remote build context (unless `DOCKER_BUILDKIT` is false, since the classic builder has no such scheme), `pre_start` hooks, jobs, secrets and configs `file`, and the files and project directories that `include` and `extends` open. Remote includes, extends and `COMPOSE_FILE` entries, any service with a `provider`, a local `cache_from` or `cache_to` (`type=local` with `src=` or `dest=`, going by the entry's last `type=` as Buildx does), an absolute `env_file` or `label_file` path that steps up with `..` from a symlink, and anything that doesn't load or is over 8 MiB are refused. Compose is then run with `-f` and `--env-file` for exactly the files that were checked, so it can't pick up a different one (it used to search parent directories), and a stack with no compose file of its own is refused. A request locks its stack exclusively and the stacks above it shared, so a parent and a child can't interleave while sibling stacks still run together. Stack locks fold case and Unicode normalization (NFC and case fold, Cherokee to its capitals), so `App` and `app`, or the NFC and NFD spellings of one name, serialize against each other even on a case-sensitive volume, where they are two directories. A journal left by an interrupted update also holds back every spelling of its stack. The stacks directory itself is refused as a stack, and so is a bind mount of it. A refused update puts the previous files back, and `clearEnvFile` refuses a `.env.drydock` that is a directory. An empty `COMPOSE_ENV_FILES` such as `,` is read the way the Compose CLI reads it, and when no env file is selected Compose is told not to look for a default one. The project-name check reads only the validated Compose files and never quotes their content. The refusal names the key and service and nothing from the files, before any Compose process starts. This checks the references the loaded model declares and refuses them before Compose runs.

## [v1.9.0] - 2026-12-18

### Added

- Releases now include `install-package.sh`, a POSIX shell installer for deb and rpm hosts, with a keyless cosign signature (`install-package.sh.bundle`) and an entry in `checksums.txt`. You download it, verify it with `cosign verify-blob`, and run it with `sudo sh`; there is no pipe to a shell. It picks the package for your distribution family and architecture (`amd64`, `arm64`, `armv7`), checks `checksums.txt` against the release's `release.yml` identity and the package against its SHA-256, and only then runs `dpkg -i` or `rpm -U`. Without `cosign` it refuses unless you pass `--skip-signature`, and the checksum is enforced either way. The enroll code comes from `--enroll-code-file` or a prompt with no echo, never an argument, and goes into `/etc/portwing/config` at mode `0600`; an existing config is kept without `--force`. The packaged unit now sets `StateDirectory=portwing` so the enrolled Edge key has a writable home under `ProtectSystem=strict`. See [Scripted install](https://portwing.codeswhat.com/docs/installation#scripted-install).
- Container events are no longer lost while the controller link is down or the Docker socket reconnects. Every `dd:container-event` (`dd:container_event` over the Edge tunnel) now carries `timeNano`, Docker's `timeNano` as a decimal string, and `dedupeKey` (`<containerId>:<timeNano>:<action>`). Events that fire during an Edge tunnel drop, or with no SSE client connected, are kept in a bounded in-memory ring (512 events, 1 MiB, 15 minutes) and sent once the next session is authenticated, after `hello`/`welcome` in Edge mode and after `dd:ack` in Standard mode. Everything newer than the last event written to a controller goes out in order, flagged `replayed: true`. When the Docker event stream reconnects it asks `/events?since=` the last event it saw, so events from a socket outage are delivered too, and the stream drops the one the daemon re-sends at the boundary, so `portwing_container_events_total` doesn't double-count. `replayed` appears only on catch-up events. The `event-replay` capability is advertised in the Edge hello, `/_portwing/info` and `dd:ack`; Drydock 1.10 consumes it. The ring is in memory only and the bounds are fixed.
- `/metrics` now exports container state and health, plus Docker lifecycle event counts. `portwing_container_state{state}` and `portwing_container_health_status{status}` are one-hot gauges on the existing `id`, `name` and `image` labels, and they cover stopped containers too, which have no resource series. `portwing_container_events_total{event}` counts `die`, `oom`, `restart`, `kill` and `health_status` events from the event stream the agent already reads, with no per-container label. Removed containers drop out of the next scrape. Restart count and disk reclaimable figures aren't included.
- `DISABLE_EXEC` and `DISABLE_COMPOSE` turn off the agent's exec, attach and compose routes, similar to Komodo's `disable_terminals` and Dozzle's `DOZZLE_ENABLE_SHELL`. They block only those routes, not command execution in general: container create plus start, `/build`, `/services/create`, `/plugins` and `/session` still work, so use Sockguard or a socket policy that denies create and start to restrict them. Both default to false and an invalid value is a startup error. With `DISABLE_EXEC`, container exec create, `/exec/{id}/start`, `/resize` and `/json`, and `/containers/{id}/attach` (including `/attach/ws`) return `403` with a JSON error, with or without a version prefix, and Edge mode refuses `exec_start` and exec requests with an `error` frame. With `DISABLE_COMPOSE`, `/_portwing/compose` returns `403`. The disabled capability is dropped from `/_portwing/info`, the Edge hello and `dd:ack`, each refusal is audited with reason `capability_disabled`, and startup logs what's disabled. The MCP server has no exec tool, so nothing changes there.
- `ALLOWED_CIDRS` restricts which source addresses can reach the Standard-mode listener, like Komodo's `allowed_ips`. It takes CIDRs or bare IPs, and anything outside the list gets a `403` before the body is read or any credential is checked, on every request that reaches a handler, `/health` included. The source is the TCP peer, or the `X-Forwarded-For` client only when the peer is in `TRUSTED_PROXIES`, resolved the way the rate limiter already does. A direct loopback connection always passes, but a client a proxy forwarded as `127.0.0.1` does not. IPv4-mapped IPv6 matches as IPv4, and an invalid entry is a startup error that names it. Refusals are audited and counted as `source_not_allowed`. It's unset by default, and in edge mode it only logs a warning.
- `SIGHUP` now reloads `TLS_CERT`, `TLS_KEY` and `TLS_CLIENT_CA` in Standard mode, so certificate renewals from certbot or cert-manager need no restart. New handshakes get the new certificate and CA bundle, and open connections keep theirs. Everything is validated first: a mismatched key pair or an empty or unparseable CA bundle is refused, the old material keeps serving, and client-certificate verification stays on. Each reload, good or refused, is logged and written to the audit log as a `tls_reload` event.
- A `readonly` key role for Standard mode, for MCP clients, scripts and monitors. Put `role=readonly` in front of a key in `authorized_keys` (`role=readonly ed25519 AAAA... mcp-client`); a line with no option stays `full`, and an unknown role or option skips the line like any malformed one. A readonly key is default-deny: `GET` and `HEAD` on `/_ping`, `/version`, `/info`, container list, inspect, logs, stats and top, image list and inspect, networks, volumes, `/events`, `/system/df`, and the `/_portwing` info, metrics and audit routes, plus `POST /_portwing/mcp`, with or without a version prefix. Everything else gets `403` with `code: "role_forbidden"`, including archive, export, exec, attach, compose, key rotation and every write. `Config.Env` is stripped from container and image inspect responses. Refusals are audited with reason `role_forbidden`, `api_request`, `compose_op` and `exec_start` audit records now carry the key's `role` next to `key_id`, `SIGHUP` reloads roles, and a rotated key keeps its root's role. Edge mode has no inbound keys, so it has no roles.
- Two fuzz targets now cover the `ALLOWED_CIDRS` parser and matcher. One checks that a rejected list is never a partial one, that stored prefixes are masked, zone-free and unmapped, and that each prefix's `String()` form parses back to the same list. The other checks `Admits` against its contract for arbitrary peer and client addresses: a direct loopback connection passes, a forwarded one doesn't, an IPv4 address and its IPv4-mapped IPv6 form get the same verdict, zones are ignored, and a `/0` entry admits its whole family. They run in every fuzz tier and in ClusterFuzzLite, which brings the inventory to twenty-three.
- Two fuzz targets now cover the generic adapter. One checks that `filterLabels` returns nil exactly when no real label is present, keeps every non-synthetic pair unchanged and nothing else, is idempotent and never aliases its input. The other drives the container-logs route with an arbitrary id and raw query against a fake daemon and checks that a bad `tail` is a 400 that never reaches the daemon, that an id can't add path segments or parameters, and that the daemon only ever sees `stdout`, `stderr`, `tail`, `since`, `until` and `follow`, with `since` and `until` passed through byte for byte and `timestamps` never set. They run in every fuzz tier and in ClusterFuzzLite, which brings the inventory to twenty-five.
- A fuzz target now drives the enrollment handler with arbitrary bodies, methods and content headers against an armed and a spent enroller. It checks that a spent endpoint always answers 401, that only the configured secret with a valid public key gets a 200, and that authorized_keys never gains an invalid line. It runs in every fuzz tier and in ClusterFuzzLite, which brings the inventory to twenty-one.
- Two fuzz targets now cover the route classifiers behind `DISABLE_EXEC` and the `readonly` key role. One checks `IsExecRoute` against an independent regexp of the daemon's exec, attach and `attach/ws` routes and that a version prefix never changes the answer. The other checks the readonly allowlist against a regexp of its documented routes, that no exec route is ever allowed, and that a `ps_args` query on a top route is refused. They run in every fuzz tier and in ClusterFuzzLite, which brings the inventory to twenty-seven.
- A fuzz target now checks the edge exec stream demuxer against an independent reference decoder under arbitrary read splits. It runs in every fuzz tier and in ClusterFuzzLite, which brings the inventory to twenty-eight.
- Two fuzz targets now cover the `ALLOWED_HOSTS` and `ALLOWED_ORIGINS` parsers. They check that a parse is deterministic, that a list is accepted exactly when every entry is valid and that a refusal names the first bad entry. They also check that the real `Admits` matchers let every accepted entry through in the forms a browser sends it. Both run in every fuzz tier and in ClusterFuzzLite, which brings the inventory to thirty.
- Two fuzz targets now load arbitrary bytes as the replay-marks file and the managed-rotation state file through the real startup paths. They check that a rejected marks file enforces nothing, that a kept mark refuses every timestamp at or below it and that a mark past the skew window is the only kind ignored. They also check that a rotation state can't register a key for a root that isn't in authorized_keys or keep a retired root key alive. Both run in every fuzz tier and in ClusterFuzzLite, which brings the inventory to thirty-two.
- Two fuzz targets now drive the managed key-rotation handlers, one for Standard mode and one for Edge mode, with arbitrary methods, paths, queries and bodies from every starting rotation state. They check that a rejected request leaves the key registry, the rotation status and the state file exactly as they were, that an accepted one is a valid prepare, commit, activate or abort, that only a root's current or pending key authenticates and that the same input gives the same answer. Both run in every fuzz tier and in ClusterFuzzLite, which brings the inventory to thirty-four.
- `dd:container-event` messages for a `die` now carry `actorAttributes.restarting` when the Docker daemon reports it (Engine API 1.57 and later). The value is the daemon's own `"true"` or `"false"` string, so Drydock reads agent and local events the same way. It is left out when the daemon doesn't send it, and Portwing never adds it.

### Changed

- An audit export now starts at the cursor instead of the oldest record and sizes its result to what it returns, so a limited poll near the tip of a 65,536-record buffer takes under 1 µs and 13 KB instead of 420 µs and 16.8 MB while holding the buffer lock. With `AUDIT_LOG` set to a file, pre-auth denial lines now cut the path, method and actor at the same limits as the in-memory buffer (4096, 64 and 256 bytes), so a denial with a 64 KiB path costs about 8 µs and 8.5 KB instead of 60 µs and 79 KB and no longer writes the whole path. Every denial still gets its own line.
- Recording a container event no longer copies the whole 512-entry replay ring once the ring is full, which cost about 220 KB and 25 µs per event; it is now about 1 KB and under 2 µs. A `/metrics` scrape with 500 containers renders in about half the time and allocates a quarter of the memory it did, because each container's labels are escaped once instead of once per series. Building the signed message for an Ed25519 request, the audit write and the readonly role check also allocate less.
- Standard mode's Docker proxy reuses pooled 32 KiB copy buffers instead of allocating new ones on every request. A non-streaming proxied request now allocates about 20 KB instead of 88 KB, and container log streams reuse their read buffer the same way. Responses are unchanged.
- `AUDIT_BUFFER_SIZE` now has a maximum of 65536 records, and a larger value is refused at startup. The audit ring is allocated up front, so an unbounded size was an unbounded allocation.
- Container log output is batched instead of handled per Docker frame. The decoder reuses one payload buffer, the Standard-mode log routes write in 32 KiB batches and only flush a follow stream (every 25 ms at most, so a quiet container's line still shows up promptly), and Edge coalesces consecutive same-stream frames into chunks of up to 32 KiB with the same message shape. On 100,000 80-byte frames, decoding went from 100,003 allocations and 8 MB to 4 allocations and 160 B, a non-follow dump from 100,000 writes and flushes to 245 writes and none, and the Edge forwarder from 100,000 messages to 20,000 (22.4 MB to 9.8 MB allocated).

### Fixed

- A Docker daemon that accepted an exec or attach upgrade and then never answered no longer holds the connection open. Standard mode now gives the dial and the wait for Docker's response 30 seconds, then answers the client `502` and frees the exec session slot instead of keeping it until the controller gives up.
- Stop, restart and wait deadlines now apply to containers whose names contain a slash, such as a link alias `webapp/db`, or an encoded slash. A `POST /containers/webapp/db/stop?t=120` used to get the plain default timeout and could be cut off before the daemon finished.
- In Edge mode, a compose request whose body can't be decoded is now written to the audit log as a `compose_op` record with outcome `error`. It used to get an error frame and no audit record.
- A replay-marks file with a skew window near the int64 maximum no longer wraps the startup ceiling and drops every mark. The ceiling now saturates, so the marks keep refusing replays.
- A signed request with no body, such as `POST /containers/{id}/start`, is now forwarded to Docker with a zero length instead of `Transfer-Encoding: chunked`, so the daemon no longer answers it with a 400. Bearer requests were already unaffected.
- Container port mappings are now reported to the controller. `details.ports` was always empty; it's now filled from the inspect response, with published ports as `host:port->port/proto` and unpublished ones as `port/proto`, in a stable order.
- Compose detection now accepts any Compose plugin at v2 or later. The check looked for the text `v2`, so the bundled v5 plugin was rejected and a legacy `docker-compose` on PATH could be used instead.
- `portwing healthcheck` now probes `BIND_ADDRESS` instead of always dialing `localhost`, so an agent bound to a specific non-loopback address is no longer reported unhealthy by the image's `HEALTHCHECK`. An unset or wildcard `BIND_ADDRESS` still probes `localhost`, and the probe always sends `Host: localhost` so the `Host` guard doesn't reject a dotted address. With `ALLOWED_CIDRS` set, that address has to be inside the list.
- A controller whose clock runs behind the agent's, but inside `MAX_CLOCK_SKEW_SECONDS`, is refused with `timestamp-skew` for about that lag after every agent restart. That is the startup replay check working as designed, so the docs now say so instead of promising no refusal window.
- The Docker event stream now asks the daemon for container events with `filters={"type":["container"]}`, since the Engine API ignores a bare `type` parameter, and drops any other event type that still arrives. Network and volume events no longer show up as container events on the generic adapter's `/api/v1/events`.
- The Edge client no longer sends a second `exec_end` when the controller ended the exec session or the tunnel dropped, which also stops one "evicting controller connection" warning per live session after a drop.
- A trailing slash on `DRYDOCK_URL`, such as `https://drydock.example.com/`, no longer makes the agent dial `//api/portwing/ws`.
- The `readonly` key role no longer passes a route behind two version prefixes, such as `/v1.47/v1.47/containers/abc/json`, which the daemon answers with 404. A `ps_args` query key spelled with percent-encoding and mixed case, such as `ps%5fARGS`, is now refused on a top route like the literal `PS_ARGS` already was.
- A malformed container id now returns `400` instead of `500` on the generic container-logs route, and on the Drydock container delete route, which shares the mapping. Valid ids the daemon doesn't know still return `404`.
- Edge mode with `ADAPTER=generic` now counts `portwing_container_events_total` too. The edge client skipped the Docker event stream for adapters that don't forward events, so the counter never moved.
- `portwing_container_events_total` now counts from agent start under `ADAPTER=generic` in Standard mode too. It only moved while an SSE client was connected, because the count lived in the per-subscriber event pump. The agent now reads the Docker event stream for the counter whether or not any client is subscribed.
- An edge agent shutting down on SIGTERM now sends the controller close 1000 "shutdown", as the docs say. It used to drop the socket before the close frame went out, so the controller saw an abnormal close (1006).
- The image health check no longer fails in edge mode when `TLS_CERT` is set. The edge operations listener serves plain HTTP, so the probe now uses HTTP there too, and startup warns that `TLS_CERT` and `TLS_KEY` are ignored in edge mode.
- The generic `/api/v1/events` stream no longer lists the daemon's `restarting` attribute on a `die` event under `labels`. It isn't a container label, so it is dropped like `exitCode` and `signal`.
- Audit export no longer undercounts a burst of identical pre-auth denials. A denial used to fold into a stored record even after an export had returned it, so an exporter already past that record never saw the increment. The ring now remembers the highest record an export has returned and stores a new record instead of folding into one at or below it. Each record's `count` covers denials not yet exported, so summing `count` across pages is exact, and the export format is unchanged.
- Folding an identical pre-auth denial no longer walks the audit ring under its lock. The lookup is constant time now, so a flood of distinct denials inside the 10 second window doesn't cost more as `AUDIT_BUFFER_SIZE` grows. Which record a denial folds into is unchanged.
- A controller `DRYDOCK_URL` with an uppercase or mixed-case scheme (`HTTPS://`, `Wss://`) now connects like its lowercase form. The `http`/`https` to `ws`/`wss` rewrite was case-sensitive, so `HTTPS://` reached the dialer unconverted and failed.
- Evicting the oldest pre-auth audit record no longer walks and shifts the whole ring under its lock. It is a constant-time queue pop now, so the cost no longer grows with `AUDIT_BUFFER_SIZE`. Which record goes, and the cursors and counts the audit API returns, are unchanged.
- A controller whose clock runs ahead of the agent no longer causes a replay-marks file write every second. The crash-protection write is rounded up 10 seconds, and a graceful shutdown still writes exact marks, so there's no refusal window after a clean restart.

### Security

- Audit records cap controller-supplied fields such as container IDs and stack directories, so a hostile controller can no longer grow the audit log by megabytes per request. Free-form fields (path, container, stack, stack directory and reason) are cut to 4096 bytes, and the others to 32 to 256, in the file sink, the in-memory buffer and the export alike. A cut field ends in `[truncated]` and is never split inside a UTF-8 character. Newlines are still escaped.
- In Edge mode, `dd:container_delete_request` and `dd:container_log_request` frames now write an `api_request` audit record. Before, a controller could force-remove a container or read its logs with no trace in the audit log. The record uses the frame type as `method` and the container ID as `path`, the same as typed exec frames, with `allowed`, `error` or `denied` as the outcome and the Docker call's duration.
- `compose_op` audit records now carry `stack_dir`, the stack directory the operation actually ran against (the caller's `stackDir`, or `stackName` when it's unset). The `stack` field is unchanged, but it's only a label when `stackDir` is set, so a `down` against one stack could be recorded under another stack's name with nothing pointing at the real target.
- Removing a root key from `authorized_keys` now revokes it on `SIGHUP` even when the rotation state file can't be written. With `KEY_ROTATION_DIR` set, a reload used to be discarded whole if the pruned state failed to save (a read-only directory or a full disk), so the removed root and its managed current and pending keys kept authenticating until a later reload or restart. The new key set now applies right away, the write error is logged at ERROR with the current key count, and the save is retried on the next reload. A stale state file can't bring the keys back after a restart, because rotation entries for roots missing from `authorized_keys` are ignored.
- The `readonly` role no longer admits a path with a `.` or `..` segment or an empty segment. `/networks/{id}`, `/volumes/{name}` and the container and image name slots take any non-empty name, so `/networks/..%2Fcontainers%2Fabc%2Fjson` passed the allowlist, skipped `Config.Env` redaction and relied on the Docker daemon to answer the unclean path with a redirect. The check runs on the decoded path, so `%2F` and `%2e%2e` spellings are refused with `403` `role_forbidden` like any other route outside the list. A single trailing slash is still fine.
- A spent enrollment endpoint now refuses with 401 before it reads the request body. It used to read and decode the body first, so a malformed or oversized body got 400 or 413 instead of the documented 401.
- Builds use Go 1.27.5, which carries upstream security fixes to `net/http` (including the HTTP/2 server), `encoding/json` and `mime/multipart` (GO-2026-7037, GO-2026-7038, GO-2026-7039 and GO-2026-7049). The agent's request path uses all three before authentication.
- A signed request is no longer charged its whole declared body against the pre-auth body pool before a byte is read. It takes a 64 KiB grant up front, after it has won one of its source's pre-auth slots, and the charge grows as bytes arrive, never past its declared length. Connections that are still waiting for a slot hold none of the pool, so one source holds grants for at most as many requests as it has pre-auth slots (16 by default) however many connections it opens. Before, a caller with a known key ID could declare a large body, send almost nothing, and hold up to a quarter of the 128 MiB pool per source, so a few dozen rotating sources could get every signed request with a body refused with 429. A request declaring more than its source's share is still refused before the read, and a charge that can't grow mid-read is refused with the same 429, audit record and metric, so a large upload can be refused partway through when its source's share or the pool fills. The controller should retry. The counting reader also no longer takes the pool lock on reads that stay within what the request already holds.
- `golang.org/x/net` moves to v0.65.0 in the agent and in the bundled Docker Compose plugin (now `v5.8.1-portwing.2`) for GO-2026-7051 and GO-2026-7052, which affect the HTTP/2 code. The bundled Docker CLI moves to 29.10.2, built with Go 1.27.5, for the standard-library side of the same advisories.
- A readonly key can no longer lock the controller out by flooding signed requests. The nonce cache was one pool shared by every key, and a nonce is recorded before the role check, so a stolen readonly key sending requests the role gate refuses could fill it and get every other key a 401 `nonce-capacity`. `NONCE_LRU_SIZE` now applies per key: a key that fills its own share is refused alone. Replay detection is unchanged and still global, so a nonce used under one key is refused under every key. Worst-case memory is `NONCE_LRU_SIZE` times the number of authorized keys.
- A readonly key can no longer starve the controller's streams. Readonly keys could open the log, stats and `/events` streams and hold every `MAX_STREAM_SESSIONS` slot, so the controller's own streams got a `503`. Keys with `role=readonly` now share at most half of the slots (at least 1), and a readonly stream past that share gets the same `503` while full-role streams keep the rest. There's no new setting.

## [v1.8.0] - 2026-12-05

### Added

- `clearEnvFile` on compose deploys removes a stale `.env.drydock` and skips `--env-file` for that run. Omitted or empty `envVars` still keep the previous file, and `clearEnvFile` together with non-empty `envVars` is rejected.

### Changed

- The bundled Docker Compose plugin moves to v5.8.1. Scheduled jobs require Docker Engine 29.10 or newer with the jobs extension enabled and a direct HTTP/2-capable path to it.

### Fixed

- The bundled Sockguard presets now match Sockguard 3.0.0. Drydock can reattach a recreated container to its additional networks through the proxy, subject to Sockguard's endpoint configuration policy.

### Security

- Startup now refuses credential files with group or world read access, group or world write access, or a non-regular file type. Use mode `0600` or `0400` for the bearer, enrollment and metrics credential files. `ALLOW_GROUP_READABLE_SECRETS=true` still permits group read access for Docker and Kubernetes secret mounts.
- The website and docs use DOMPurify 3.5.1 to pick up the [GHSA-hrxw-jjj6-2g2j](https://github.com/advisories/GHSA-hrxw-jjj6-2g2j) fix.

## [v1.7.1] - 2026-12-02

### Security

- Unauthenticated callers could hold the pre-auth body pool and get signed requests refused with 429 (GHSA-x9mf-hwwc-68p3). A signed request with an unknown key or malformed signature headers is now refused before any of the agent-wide pre-auth body pool is reserved for it. Before, the pool was charged first, so a few unauthenticated sources could hold all of it and every correctly signed request with a body got 429. These requests are answered as verification would answer them (401 with `X-Portwing-Reason`, or 429 once the source is locked out) and count as failed attempts. A body read that the client aborts before it completes now counts toward the source's stall budget, and a read that fails for any reason other than the size cap gets a 400 instead of 413.
- A signed request captured before an agent restart can no longer be replayed once after it. The nonce cache is per process and the startup check only refuses timestamps older than the start, so a request dated ahead of the agent's clock (up to `MAX_CLOCK_SKEW_SECONDS`) verified again whenever the downtime was shorter than its lead. The agent now keeps the highest accepted timestamp per key in `replay-marks.json` under `STATE_DIR` and refuses that key's requests signed at or below it with the usual `timestamp-skew`. A fresh request still verifies at once after a restart; nothing is refused for a period after startup. A request dated ahead of the agent's clock is written to disk before it is accepted, so a crash can't reopen it as long as the write succeeds (if it fails, the request is still accepted, with a warning and a 30-second pause on further writes), and the rest are saved at graceful shutdown. A request signed in the same second as the key's last accepted one is refused and passes when re-signed with a later timestamp. With `STATE_DIR` unset, missing or not a directory, the start-time check is the only protection, as before, with one log line. A readable but unwritable `STATE_DIR` still enforces the marks it holds and records no new ones. Marks are kept for twice the skew window, never less than a day, so a wide `MAX_CLOCK_SKEW_SECONDS` doesn't prune a mark that can still be replayed. A controller whose clock moved backwards across a restart is refused until it passes its old mark, at most about two skew windows.
- A mixed-case registry host in an image reference no longer misses the request's registry login. Docker looks a credential up under the exact host spelling an image names, so with `registryAuth.server` set to `reg.example.com` and an image written `Reg.Example.COM/team/app`, the file-store pin and the saved login (both lowercase only) were missed, and the pull went to the operator's credential helper or ran anonymous. Any other-case spelling of the supplied host found in `registryAuth.server`, the stack's compose files, `.env.drydock`, `.env` and the files the request sent now gets the same pin and a copy of the saved login, up to 32 spellings (past that, the rest are skipped with a warning). This includes the Docker Hub names, and a server with a port also matches an image written `${HOST}:${PORT}` with the host and port in separate variables. A mixed-case host that appears only in a file the request didn't send (such as a Dockerfile already on disk), in the agent's own environment, or assembled by Compose from smaller pieces of the name isn't covered, so write registry hosts in lowercase there.
- Examples now pin Sockguard 3.0.0 (2.4.6 is affected by GHSA-mf7f-7vq6-9w8f).

### Added

- Five more fuzz targets cover parsers of request and operator input that had none: the `X-Portwing-Timeout-Ms` header, forwarded-for hops, the audit export cursor, the origin and host allowlists, and the operator's Docker `config.json`. They run in every fuzz tier and in ClusterFuzzLite, which brings the inventory to twenty.

## [v1.7.0] - 2026-11-30

### Security

- A source past its failed-attempt limit can no longer keep testing bearer guesses for the rest of the window. Before, a wrong `TOKEN` or warmed `TOKEN_HASH` credential got 429 but was still compared and not counted, so one address could try guesses all minute. A locked-out source now gets 10 further bearer comparisons per window, reserved before each runs. A correct credential returns its reservation, so only wrong guesses spend it. Once it is spent, bearer requests from that source get the existing 429 without being compared until the window ends, so a controller sharing an address with a noisy caller can be refused until then (an Ed25519 signature is unaffected, and so is the one cold `TOKEN_HASH` recovery comparison). The docs no longer say the failure threshold slows guessing by itself.
- When the failed-attempt table is full, the sources it can't track no longer get unlimited bearer comparisons. They count as locked out and now share one allowance of 10 further comparisons per window between them (a correct credential returns its reservation), after which their bearer requests get the existing 429 without being compared.
- Signed requests can no longer fill the agent's memory with bodies it is still buffering before authentication. Bodies are now reserved from one agent-wide 128 MiB pool (`PREAUTH_BODY_BUDGET_BYTES`; non-positive disables it), and one source (an IPv4 address or an IPv6 /64) may hold at most 1/4 of it. Each request is charged the full body it may buffer (its declared length when known and within the cap, otherwise the cap), so a 32 MiB Compose upload counts as 32 MiB. A request that would exceed its source's share or the pool's remaining bytes gets the usual 429 before its body is read, and the charge comes back as soon as verification ends. Before, only the 1 MiB per-request cap and the per-source slot count limited it, so enough sources could buffer without bound.
- A Compose request that supplies `registryAuth` no longer shares registry login state with other requests. Its `docker login` and Compose command now run against a private, request-scoped `DOCKER_CONFIG` (`0700`, removed when the request ends on every path) that copies the operator's config minus the supplied registry's `credHelpers` and `auths` entries. Before, two overlapping deploys logging in to one registry with different credentials wrote the same config, so one could pull with the other's identity, and a login outlived its request. The operator's `credsStore` and credential helpers for other registries still apply, and a request without `registryAuth` uses the operator's config unchanged. The request's login is never written to the operator's config.
- A standard-mode request that declares a body and then stalls can no longer hold its connection open before authentication through the replies net/http sends on its own. An unsupported `Expect` header gets a 417 before any Portwing handler runs, and net/http then drains the unsent body with no deadline. The HTTP server now has a 10s `ReadTimeout` for that phase, replaced by the existing per-request deadline and cleared once a request authenticates, so authenticated uploads and streams are not cut off.
- A release is now published after it is verified instead of before. GoReleaser creates the GitHub release as a draft and pushes the image under a `staging-<version>` tag only. The Grype scan, the cosign and attestation check and the package check run on that image's digest, and a final promote job then adds the `<version>` tag (and `latest` for stable versions) to the verified digest and publishes the release. Before this, the version tag and `latest` went public before any of those gates ran, so a failed gate left a vulnerable image live.
- One source can no longer fill every large signed Compose upload slot. Signed Compose bodies over 1 MiB (or of unknown length) are buffered before the signature is checked, and a single unauthenticated address could hold all four agent-wide slots and turn every other controller's large deploy away with 503. Each source now holds at most one, a request with an unknown key or malformed signature headers is refused before it takes a slot, and a signed body that stalls past the read deadline counts toward that source's failed-attempt limit (and is answered with a closing 408 instead of leaving the half-sent body to be drained).
- A request that declares a body and never sends it can no longer hold a connection open without credentials. Replies that ServeMux or net/http produce before any Portwing handler runs (path-cleaning redirects, 404 and 405 replies, `OPTIONS *`) now time out the unsent body, answer, and close. `OPTIONS *` now gets a 400 instead of net/http's default reply. Authenticated requests are unaffected, so uploads and streams keep their current timing.
- `TOKEN_HASH` now has to carry an Argon2id hash of at least 16 bytes, and a request that presents no credential is rejected as unauthenticated before any hash comparison. A hand-made hash of one or two bytes could match a random credential by chance (and then lock out the real one), and a hash of the empty string could authenticate a request with no credential. Hashes from `portwing hash-token` are 32 bytes and aren't affected.
- Unversioned (legacy) request signatures are now refused when the request path needs percent-encoding. Before, `/containers/abc%2Fstop` verified against a signature made for `/containers/abc/stop`, and a version 2 signature over a path containing `%` could be replayed as legacy. Clients that percent-encode path segments need to sign with version 2 or later.
- The Compose and `docker login` child processes no longer inherit the agent's own credential variables (`TOKEN`, `TOKEN_HASH`, `DD_AGENT_SECRET`, `ENROLLMENT_TOKEN`, `ENROLL_CODE` and their `_FILE` forms). A stack that interpolated `${TOKEN}` used to receive the agent's bearer secret in its container config. `PATH`, `HOME`, `DOCKER_CONFIG` and the `COMPOSE_*` variables still pass through.
- `portwing hash-token` no longer echoes the credential while you type it on a terminal. Piped input works as before. On platforms where echo can't be turned off, it refuses terminal input and asks for a pipe.
- The reply to an HTTP proxy CONNECT is now capped at 16 KiB before controller TLS starts. A proxy (or anyone on the plaintext hop to it) could previously stream header bytes with no limit for the whole handshake timeout. A proxy that sends data ahead of the TLS handshake is refused.
- Authenticated responses now carry `Cache-Control: no-store`, including denials, Docker proxy replies (Docker's own cache directives are replaced) and the Drydock and generic event streams (`no-cache, no-store`). The credential travels in custom headers, which a shared cache doesn't treat as making a response private the way it does for `Authorization`, so a cache that reused fresh responses by URL could have served inventory to another caller.
- The edge-mode operations listener now has a read timeout (10s) and an idle timeout (120s), so a peer that sends one request and goes quiet can't hold a connection open indefinitely. Writes carry a 30s inactivity deadline that renews as the response drains, so a peer that stops reading a large audit export loses its connection, while a slow reader that keeps up isn't cut off.
- A pending `ENROLL_CODE` no longer reaches the logs through other controller-supplied text. The compat-level warning, steady-state error frames, an unexpected welcome type and websocket close-frame text are redacted or dropped the way hello rejections already were. A close now logs only its status code.
- `OPTIONS *` on the edge-mode operations listener now reaches Portwing's own handler chain and gets a 400 with the connection closed. net/http used to answer it before any handler ran and drain the request body with no deadline, so a peer that declared a body and never sent it could hold the connection open. The listener's read timeout now bounds that, and `POST /health` with an unsent body is closed inside the same timeout.
- Single-use enrollment can no longer succeed twice when two agents share one `authorized_keys` file and the same bootstrap credential. The burn check and the key append now run under an exclusive lock on the file, re-read through the locked descriptor, so the second agent gets a 401 and disarms. If the lock can't be taken, enrollment fails with a 500 and writes nothing.
- The agent ID and the signature-lock file in `STATE_DIR` are now opened without following a symlink, and on Linux and macOS a file owned by anyone but the agent's UID or root is refused at startup. A live reload that fails keeps the locks already in memory. The authentication and configuration guides no longer say group write on the state directory is always fine: provision it `0700` and agent-owned, and allow group write only when every writer is trusted to administer signing policy.
- Source image builds can no longer pick up local credential files. The build context was allow-by-default, so a `.env`, key, PEM or bearer file in the checkout could be copied into the development image or a shared builder layer by `COPY . .`. `.dockerignore` now denies everything except `go.mod`, `go.sum`, the Go sources under `cmd/` and `internal/`, the embedded banner, the ClusterFuzzLite inputs and the staged release binaries, and re-excludes credential and state files as a second control. The from-source Dockerfiles copy only `cmd/` and `internal/`, and `Dockerfile.dev` builds in its own stage so the final image carries just the binary. The package release contract checks all of it.
- The standalone guide no longer starts the agent with a fixed credential. The runnable `docker run` set `TOKEN=my-secret`, so anyone who could reach the loopback listener on a shared host could drive the mounted Docker daemon with a published value. It now generates a random credential in an owner-only directory, mounts it read-only through `TOKEN_FILE`, and writes a matching header file for the guide's own clients. A docs test runs the block and checks the credential never reaches `docker run` arguments.
- The setup examples no longer write a credential before restricting access. The Standard and Edge recipes created the bearer file or private key under the shell's umask and tightened it afterward, so on a host with a permissive umask another local user could read it in between, and the quick start never tightened it at all. The README, quick start, getting-started guide, website copy and Compose headers now create an owner-only directory, write each credential under `umask 077` without overwriting an existing one, and only then hand it to UID 65532. The Kubernetes recipes stage credentials in a private temporary directory that is removed when the import ends, whether it succeeds or fails. A docs test runs the recipes under `umask 022` and checks the mode at the first write.
- The streaming and API examples no longer put the bearer credential in curl's argument list. `-H "Authorization: Bearer $TOKEN"` stays visible in process listings for the whole life of a log or event stream, so another account on the client host could read it. The standalone, API reference, audit logging and observability guides now read the header from an owner-only file (`curl -H "@$AUTH_HEADER_FILE"`) that is removed when the shell exits, the same way `scripts/drydock-compat-check.sh` already did. The API reference also drops its literal `TOKEN=my-secret`. A docs test runs every example against a stub curl and checks the credential is absent from all arguments.
- Proxy credentials are no longer sent over a plaintext first hop. A `user:pass@` in an `http://` or `socks5://` `HTTPS_PROXY` or `HTTP_PROXY` URL put a reusable Basic credential on the wire between the agent and the proxy, even with a verified `wss://` controller. The agent now refuses to connect through such a proxy and says why, unless `ALLOW_INSECURE_PROXY_AUTH=true` is set for a hop protected another way. An `https://` proxy is now supported and carries credentials under TLS verified against the system roots and the proxy's hostname, independent of `CA_CERT` and `TLS_SKIP_VERIFY`. Proxies without credentials and `NO_PROXY` behave as before. A proxy's refusal now reports only its numeric status, and an unreadable reply a fixed description, so text a proxy reflects can't reach the logs.
- Startup now warns when `TOKEN_FILE`, `DD_AGENT_SECRET_FILE`, `ENROLLMENT_TOKEN_FILE` or `ENROLL_CODE_FILE` is group- or world-readable, group- or world-writable, or not a regular file. The file is still read in this release, and the next minor release refuses to start on it, so run `chmod 0600` on it now. A mount that can't be tightened, such as a Docker or Kubernetes secret shared through a group, can set `ALLOW_GROUP_READABLE_SECRETS=true` to allow a group-readable file; it never excuses a world-readable one. Before, these files were read with no permission check at all, unlike the key files.
- Prometheus no longer has to scrape with the bearer that controls Docker. Set `PORTWING_METRICS_AUTH_FILE` to a file holding a second, read-only credential and the agent accepts it on `GET` and `HEAD` requests to `/metrics` only. Every other route, including `/_portwing/metrics`, refuses it through the usual 401, and the standard credential still works on `/metrics`. The file is read and permission-checked like `TOKEN_FILE`, and startup fails if it's empty, matches `TOKEN` or the armed `ENROLLMENT_TOKEN`, or verifies against `TOKEN_HASH`. The metrics credential is compared first, with no allowance, since it's a high-entropy file secret. A valid scrape from a locked-out shared address succeeds and never spends the one cold `TOKEN_HASH` recovery, so the controller can still recover after it. A value that isn't the metrics credential is handled exactly as without one: wrong values count as failures, and a valid control bearer still gets its cold recovery. With the variable unset nothing changes. The Compose and Kubernetes observability examples now scrape with it, so a leaked Prometheus credential can't reach the Docker API. If you used the example before, create the new secret and rotate the bearer the old scraper held.
- A signed request accepted just before a restart can no longer be replayed once after it. The nonce cache lives in memory, so the new process had no record of the old one's nonces and a captured request stayed valid for up to twice the clock-skew window. The verifier now records when it started and refuses any request signed before that start, with a 1s grace, compared in whole Unix seconds. This holds for legacy, version 2 and version 3 signatures alike. The refusal is the existing 401 with `X-Portwing-Reason: timestamp-skew`, so nothing changes on the wire, and a request signed after the agent came up verifies at once.
- A Compose request with `registryAuth` can no longer have its login land in a host credential helper. The request-scoped Docker config pinned the supplied registry to the file store only when the operator's config had a `credsStore`. With none, and nothing left in `auths` once the supplied registry was removed, the Docker CLI auto-selected a host helper (the macOS keychain, a desktop store), so the login was written to a shared store and outlived the request. The file-store override for the supplied registry is now always written.
- A Compose request's registry login can no longer miss the file-store override by how the registry is spelled. The override keys and `docker login` used different forms of `registryAuth.server`, so a mixed-case `https://` host could miss the override and write to a shared credential helper, and a login to `index.docker.io` could be stored under a key a private Docker Hub pull never looked up. The server is now normalized once (lowercase, scheme and path removed, `docker.io`, `index.docker.io`, `registry-1.docker.io` and `https://index.docker.io/v1/` all mapped to `docker.io`), `docker login` receives that value, and the override and the entries dropped from the request's config copy, including Docker Hub's legacy `https://index.docker.io/v1/` key, are all derived from it.
- A flood of unauthenticated requests can no longer push the audit ring's privileged records out. `auth_failure`, `rate_limited`, denied `enrollment` (a wrong or spent credential, or a refused plaintext transport) and pre-auth denied `api_request` records shared the 256-record buffer with everything else, so a few hundred bad requests overwrote what authenticated callers had done. Identical denials (same event, reason, source, route, outcome and status) within 10 seconds now fold into one record, and pre-auth records never hold more than a quarter of the buffer (rounded down, so a buffer under four records keeps none and `AUDIT_BUFFER_SIZE=1` can no longer lose its one control record to a single denial), dropping the oldest of their own first. The `AUDIT_LOG` sink and the auth-failure and rate-limit metrics still count every denial; only the buffer's copy is folded or dropped. Requests the origin or host guard refuses now also count in `portwing_auth_failures_total` under the reasons `origin_not_allowed` and `host_not_allowed`, so an operator with the sink off can tell them from other 403s. Denied enrollments count there too, under `enrollment_bad_credential`, `enrollment_spent` and `enrollment_transport_refused`. A request that authenticated only with the read-only `PORTWING_METRICS_AUTH_FILE` credential is budgeted the same way, so a scrape flood can't displace control records.
- A Compose request with `registryAuth` no longer pulls as the operator when the agent's environment sets `DOCKER_AUTH_CONFIG`. The variable passed through to `docker login` and Compose, so an entry for the supplied registry in it could still supply the operator's credentials after the request's own login. The children now get `DOCKER_AUTH_CONFIG` with that registry and its aliases removed (decoded case-insensitively like the config file, so an `Auths` field beside `auths` can't keep it), other registries kept, and the variable dropped when none are left (or when it isn't valid JSON). Requests without `registryAuth` see it unchanged.

### Added

- Audit ring and export records gain an optional `count` field, set on a coalesced pre-auth denial to the number of denials it stands for. It is omitted when a record stands for one, so a missing `count` means 1. Existing consumers that ignore unknown fields are unaffected.

### Changed

- The lefthook pre-push hook now tests and lints only the Go packages a push changes, and drops the GoReleaser snapshot and fuzz smoke. Full suites, fuzzing and release builds stay in CI, with the same required checks.
- A new CI job runs the shell contract scripts under a real bash 3.2.57 (the macOS system bash), so a bash 4 feature in a script fails the job instead of surfacing on someone's Mac.
- Releases now include `checksums.txt.sigstore.json`, the same cosign keyless signature as `checksums.txt.bundle` under a name OpenSSF Scorecard's Signed-Releases check recognises (it ignores `*.bundle`). Nothing was renamed or removed, and `cosign verify-blob --bundle` works with either file.
- PRs that touch the image Dockerfiles, `go.mod`, `go.sum` or `.goreleaser.yml` now build the `compose-builder` stage for amd64, arm64 and arm/v7 in one cold buildx run (`Image: Compose Stage Build`, advisory). That's the condition that broke the v1.6.1 release image, and no PR check covered it before. `RELEASING.md` now requires the same single-invocation, fresh-builder build before tagging.
- `scripts/install.sh` now stops when `cosign` isn't installed instead of warning and installing on the checksum alone, because a checksum published next to the archive doesn't show who built it. Set `PORTWING_REQUIRE_SIGNATURE=0` to opt out explicitly (it still warns). A missing bundle or a signature `cosign` rejects always aborts before anything is extracted or installed.
- Four new fuzz targets cover parsers that had none: the edge frame reader, the signature header precheck, the Drydock message and Docker event payloads, and Compose YAML, env file and project name handling. They run in every fuzz tier and in ClusterFuzzLite, which brings the inventory to fifteen. `FuzzParseImageRef` and `FuzzParseLabels` stay seed-replay-only in the nightly because both are saturated (millions of executions, no new inputs).
- A PR into `main` now runs the pre-tag release build in CI. `Image: Compose Stage Build` ignores its path filter on those PRs and always builds the Compose stage for all three platforms in one buildx run, and a new `Release: GoReleaser Snapshot` job runs `goreleaser release --snapshot --clean --skip=docker,sbom,sign,publish` against the config being promoted. The snapshot skips the container image because its `rootfs` stage needs QEMU for arm64 and armv7; the stage that broke the 2026-11-27 release is covered by the Compose job. Both are advisory. `RELEASING.md` names them as the pre-tag gate, with the NAS as the fallback.

### Fixed

- While the table of sources with stalled signed uploads is full, a new source that isn't in it now gets the same shortened body-read deadline and single concurrent read as an over-budget source. Before, it held its pre-auth slot for the full 10-second read interval and was only refused with 429 afterwards. The check is repeated after the request is admitted, so a request that queued while the table was filling gets the shortened deadline too.
- A Compose request with `registryAuth` no longer crashes the agent when the operator's Docker config has `"credHelpers": null` alongside a `credsStore`. The null decoded to a nil map and the first credentialed request panicked assigning the file-store override into it.
- A Compose request with `registryAuth` can no longer get the operator's credentials back through a differently cased credential field. The request-scoped config matched `auths`, `credHelpers` and `credsStore` by exact name, but the Docker CLI decodes them case-insensitively, so a `credhelpers` entry survived next to the generated `credHelpers` and could select the shared helper, and an `Auths` block next to `auths` could restore the operator's entry for the supplied registry. Every spelling is now merged, filtered and removed from the copy, and exactly one canonical field of each is written. Unknown fields are kept as they were.
- A Compose request's Docker Hub login is now found when the image names `registry-1.docker.io`. `docker login` stores Docker Hub credentials only under `https://index.docker.io/v1/`, and the Docker CLI maps just `docker.io` and `index.docker.io` onto that key, so Compose looked up the literal `registry-1.docker.io`, missed the request's login and could fall to the operator's helper. For Docker Hub the request-scoped config drops the operator's entries for all of them and pins every one to the file store, and once `docker login` succeeds the entry Docker saved (including an identity credential, if it saved one) is copied unchanged to `docker.io`, `index.docker.io`, `registry-1.docker.io` and the legacy key. It isn't built from the raw request, because Docker strips a trailing line ending from the password and the pull has to use what the login stored.
- A Compose request with `registryAuth` no longer loses the host's default credential helper for other registries. The request-scoped config always carries a `credHelpers` override for the supplied registry, and the Docker CLI only auto-selects its platform helper (`osxkeychain`, `secretservice`, `pass` or `wincred`, when its `docker-credential-*` binary is on `PATH`) for a config with no credential state, so a stack that also pulled from a second private registry through that helper started failing. When the operator's config has no `credsStore`, `credHelpers` or `auths`, the helper the CLI would have detected is now written into the copy's `credsStore`, and the supplied registry is still pinned to the file store.
- While the table of sources with stalled signed uploads is full, a new source that isn't in it now gets the same shortened body-read deadline and single concurrent read as an over-budget source. Before, it held its pre-auth slot for the full 10-second read interval and was only refused with 429 afterwards.
- A source that has used up its failed-attempt budget no longer gets a blanket 429 on every request. It gets one concurrent pre-auth body read on a shortened deadline, so a valid signed upload from a shared address still goes through while a stalled body is still cut off quickly. A second concurrent read from the same source is refused with 429.
- The `latest` image tag and GitHub `latest` release now reconcile to the newest published stable release in a separate job after the version is tagged and published, so an out-of-order or retried release can't move `latest` backwards. A same-tag draft is only deleted when the release workflow created it.
- `portwing hash-token` now registers its signal handler before turning echo off, so an interrupt in that window still restores the terminal. The `examples/README.md` edge walkthrough prints the public key before the `chown` that makes the key file unreadable.
- A spent cold `TOKEN_HASH` recovery comparison no longer carries into the source's next failure window. When enrollment or another check started a fresh window after the old one expired, the spent flag stayed set, so at the next lockout even the first correct credential got 429. Every path that resets a window now clears it.
- A signed request body that stalls past the pre-auth read deadline no longer spends the source's credential-failure budget. It still gets the closing 408, but ten stalled uploads from a slow controller used to push its address into lockout, so enrollment answered 429 and a cold `TOKEN_HASH` request fell back to one-shot recovery. Stalls now count against their own per-source budget, which still ends in 429 so one address can't keep re-opening stalled uploads.
- A controller sharing an address with a noisy caller is no longer locked out of a `TOKEN_HASH` agent that hasn't verified anything yet. Before the first success, a locked-out source was refused with 429 without its credential being compared at all. It now gets one cold comparison per failure window, at most one such comparison runs at a time inside the existing cap of two derivations, a refusal for capacity leaves the opportunity available, and a failed comparison doesn't extend the window. Another caller on the same address can use the opportunity first, and an Ed25519 key is unaffected.
- The two inputs that crashed the nightly Compose request fuzzer on 11-26 and 11-27 (a file path that is also a directory prefix of another file) are now committed as seed corpus entries, so the regression check runs them on every `go test`.
- The quality-lane notifier now opens a tracking issue when a scheduled run is cancelled, not just when it fails, so a cron run that never finished no longer goes unnoticed. It also watches the ZAP Baseline, Grype & Gosec and OpenSSF Scorecard workflows. A cancelled manual run still does nothing.
- `AGENTS.md` listed three direct dependencies when `go.mod` has six. The list now matches, and `scripts/go-direct-deps-test.sh` fails the release checks if `go.mod` or the `x/crypto` imports drift from it.
- `AGENTS.md` said the fuzz smoke and the ClusterFuzzLite tier cover ten targets. There are eleven, and the counts now say so.
- A new test builds the binary with the release `-X` version override and checks `portwing version` prints it, so a change that makes `AgentVersion` ignore the linker flag can't ship a release reporting `0.0.0-dev`.
- An HTTP proxy that refuses the controller tunnel without a reason phrase (a bare `HTTP/1.1 403`) no longer crashes the agent. The CONNECT exchange moved out of the websocket library, which indexed into the missing text and panicked. A refusal is now a normal dial error and the agent keeps retrying with its health and metrics listener up.
- The native package install and upgrade commands in the installation guide, the README and the website now run `cosign verify-blob` first and install only if it passes. They used to install as root and verify afterward, or not at all. The release contract check enforces the order.
- The Kubernetes observability example now mounts only `tls.crt` from the `portwing-tls` secret into Prometheus. It used to mount the whole secret, which handed the scraper the server private key it never needed.
- The guides now say what `SIGNATURE_MIN_VERSION=2` can and can't prove. It refuses a request with no version header and verifies the full version 2 target, but for a query-free path the legacy and version 2 messages are the same bytes, so it can't show which version the signer chose. Use `3` for that. A new table test pins the overlapping case at minimums 2 and 3.
- The config package's mutation-testing gaps around first-start enrollment, the Docker socket probe and the `TLS_CLIENT_CA` guard are covered with boundary and negation tests, so the config efficacy and mutator-coverage gates can pass again. The enrollment-code character check moved into a small helper, and the bracketed-host parse uses `strings.Cut`, with the same behaviour, so each comparison is covered and none is an equivalent mutant.

## [v1.6.2] - 2026-11-29

v1.6.1 was tagged but never published: GoReleaser failed on the image build, so there's no GitHub release and no images for it. v1.6.2 carries everything listed under v1.6.1 below.

### Fixed

- The release image's bundled Compose build no longer fails on missing `go.sum` entries. The Compose build stage in `Dockerfile.release`, `Dockerfile` and `Dockerfile.armv7` runs `go mod tidy` after the patched `go get`, so the transitive modules it pulls forward get their checksums before `go mod verify` and the build.

## [v1.6.1] - 2026-11-27

### Changed

- Docker builds keep the Go build and module caches in BuildKit cache mounts, so rebuilds skip re-downloading and recompiling unchanged packages. Image contents and release reproducibility are unchanged.
- Compose project-name detection now parses with go-yaml v4 (was v3). Behavior is the same for valid compose files, and tests pin duplicate keys, anchors, merge keys, tabs and multi-document input.

### Fixed

- First-start enrollment is stricter about its key directory. A failed final directory sync after the key is linked no longer deletes the pending marker, so the next start still enrolls. The enrollment lock file and marker are opened without following symlinks, and the agent refuses a lock that isn't a private regular file it owns, or a key directory owned by another user.
- A compose request whose `files` (or its `envVars` file) conflict, such as `0` next to `0/0`, or two keys that clean to the same path, is now rejected up front with a validation error. Before, validation accepted it and the write failed afterwards. Found by the nightly deep fuzz, with three regression seeds added.

### Security

- The bundled Docker CLI moves to 29.10.1 (built with Go 1.27.4) for GO-2026-6859, and the bundled Compose plugin (now `v5.5.1-portwing.8`) is rebuilt on OpenTelemetry v1.47.0 for GHSA-q7gw-24fr-5p69. CI now checks the linked OpenTelemetry SDK and trace versions in the Compose binaries in the source-image scan.
- Container log decode failures no longer write the raw container ID to the debug log. Control characters are stripped and the value is length-capped first.
- `Dockerfile` and `Dockerfile.release` no longer have a `FROM` line that resolves a build argument. The rootfs stage copies the three checksum-pinned Docker CLI tarballs and picks the one for the target architecture, which clears the Scorecard Pinned-Dependencies alerts.

## [v1.6.0] - 2026-11-26

### Added

- Edge tests pin how encoded dot segments are handled in proxied paths and the bounds of the response size cap. Test coverage only, no runtime change.
- Docs describe how a controller-managed Portwing upgrade works today with no agent change, why Standard mode is out of scope, and the rollback gap if the replacement never connects, with the operator recovery steps.
- New `dd:request-timeout` capability. A controller can send a per-request deadline hint, `timeoutMs` on an Edge request or the `X-Portwing-Timeout-Ms` header in Standard mode, clamped to 1 s to 15 min, so a long `stop`, `wait`, `images/load` or prune no longer dies at `REQUEST_TIMEOUT`. The hint is advisory (malformed means no hint), non-stream only, and starts counting at dispatch. `dd:ack` now also lists the agent's capabilities.
- `POST /containers/{id}/stop` and `/restart` with `t=N` get a deadline of `max(REQUEST_TIMEOUT, N + 15 s)`, and `/wait` gets 15 min, without needing a hint, so `docker stop -t 60` through the Standard proxy works.
- Edge first-start enrollment. Set `ENROLL_CODE` (or `ENROLL_CODE_FILE`) with `DRYDOCK_URL` and no `PRIVATE_KEY_FILE`, and the agent generates an Ed25519 key under `STATE_DIR` (0600, written atomically, never overwritten), sends the single-use code in its signed hello, and drops the code once the controller welcomes it. Later starts connect without the code. It advertises the `dd:enroll` capability only while enrolling, so old controllers aren't affected, and it needs a Drydock that supports it. An explicit `PRIVATE_KEY_FILE` always wins. The seven `enroll-*` rejection codes are classified (six terminal, `enroll-rate-limited` retries). The key directory must not be group- or world-writable (the agent refuses to start and says to `chmod 700` it), and two first starts on one volume at once no longer fail or re-mark a confirmed key pending.

### Changed

- CI: a promotion PR whose merged tree equals a dev tree that a full push run already verified now reports Lint, Workflow Security, GoReleaser Config and Qlty Check from that run instead of repeating them, at step level, so every required context still reports success. Build & Test, Govulncheck, Commit Message, fuzzing, CodeQL, Codecov and Website Browser Checks still run in full, and any lookup error falls back to the full run.
- A non-stream Docker deadline overrun now returns an Edge `error` frame with `code: "request_timeout"`. Standard mode answers `504` with `X-Portwing-Code: request_timeout` when the request carried the hint or hit an auto-deadline route, and keeps `502` for a plain default timeout. Standard also strips `X-Portwing-Timeout-Ms` before forwarding to the daemon.
- Edge agents advertise a `dd:cancel` capability and accept a `dd:cancel` frame (`requestId`, optional `reason`) that abandons one in-flight request. The Docker call or stream is cancelled, the admission slot, exec slot and streamed-body budget are released, and a pending upload is discarded like `request-cancelled`. The agent then sends one terminal frame: `error` with `code: "cancelled"`, or `stream_end` with `reason: "cancelled"` once a stream header was sent. An unknown or finished id is a silent no-op. Audit records for a cancelled request carry outcome `cancelled` and the controller's reason. Old controllers never send the frame, so nothing changes for them.

### Removed

- BREAKING: macOS binaries and the Homebrew cask are no longer published. The binary wasn't Developer ID signed, so Gatekeeper blocked it on real Macs. On a Mac, run the container image with Docker Desktop, OrbStack or Colima. `scripts/install.sh` now exits with that pointer on macOS.

## [v1.5.0] - 2026-11-24

### Added

- Standard mode logs a startup WARN when token authentication is enabled, TLS is off and the listen address isn't loopback, since the shared secret then travels in plaintext and Drydock refuses that pairing.
- Compose deploy `files` entries can be an object with `content` and an optional `mode` (masked to 0755), so a shipped script can run during a build and a config file can be read by a non-root container user. Plain string values still work and stay 0600.

### Changed

- Docs examples no longer pair a token with plaintext HTTP on a port published to all interfaces. The Drydock pairing, connection-modes, Watchtower migration and MCP examples use TLS, and the hardened quickstart explains Sockguard's `allowed_bind_mounts` allowlist. The Edge quickstart shows a `docker run` keygen and names Drydock's `DD_PORTWING_AUTHORIZED_KEYS`.
- Docs and OpenAPI corrections: the generic `/api/v1/containers` response has its own flat `GenericContainer` schema, key-rotation endpoints accept signature v3 (and v2 only for a key not yet locked to v3), `REQUEST_TIMEOUT` is documented as a total timeout with non-follow log reads bounded by idleness, the 32 MiB compose request cap is documented, the auth rate-limit window is described as fixed rather than sliding, the exec audit `container` field is documented as the request path, and the audit log's `copytruncate` rotation requirement and the `portwing-with-exec.yaml` preset's lack of container attach are spelled out.
- The observability docs now state what the host metrics measure in a container deployment and which mounts (`network_mode: host`, the Docker data root) host-accurate network and disk figures need.

### Fixed

- Edge backpressure no longer evicts a slow but still-draining controller when the producer is descheduled past the stall window. Progress the pump made is now counted even if its wake signal was missed.
- The Docker client's connections now close after sitting idle for 90 s. They had no idle timeout, so after a burst of requests the idle connections and their goroutines stayed until the process exited.
- Graceful shutdown no longer waits out its deadline on an open SSE, follow-log or event stream. Streams now end when shutdown starts, so the audit log closes promptly.
- A Standard-mode attach or exec hijack no longer holds its Docker connection open after the controller hangs up. Portwing still treats the hang-up as a stdin half-close and keeps relaying Docker output, but closes both ends once Docker has sent nothing for 30 s. A client that half-closes stdin and then waits longer than that for output is disconnected.
- Valid requests no longer get sporadic 429s. The per-IP in-flight slot (2) and the failed-auth lockout were applied before credentials were checked, so a third request from one address overlapping two others, or any request from an address that had earlier failures, was refused despite valid credentials. Credentials are now verified first and the lockout only decides whether a failed check answers 401 or 429. A locked-out source is still verified only when that is cheap (an Ed25519 signature, a raw `TOKEN`, or a `TOKEN_HASH` whose derivation is already cached). A locked-out source whose `TOKEN_HASH` check would need a cold Argon2 derivation gets 429 without one, so it can't hold the agent-wide derivation slots. Once the limiter table is full, an untracked source with failing credentials gets 429 while valid credentials still pass. At most 4 compose-sized (over 1 MiB) signed bodies are held in memory agent-wide, and each keeps its slot until the compose handler returns, so a fifth gets 503 with `Retry-After: 1` meanwhile. Reading and verifying a request now takes one of 16 slots per source (IPv4 address or IPv6 /64). A request that finds them all busy waits instead of being refused, and gets 503 with `Retry-After: 1` only if it is still waiting at the 10 s read deadline.
- Signed compose requests can now carry the documented 32 MiB body. The signed-body cap is 32 MiB for `POST /_portwing/compose` (at most four such bodies buffered at once, then `503`), and stays 1 MiB elsewhere.
- Docs: `TRUSTED_PROXIES` now has a reverse-proxy section in Connection modes covering what it changes for client-IP keying, with an example.
- Edge upload reassembly no longer holds 2-3x its 512 MB / 1 GB budget. The budget is charged for the buffer's real capacity, an upload that declares its `Content-Length` is allocated once, growth that would pass the budget is refused before it allocates, and the finished body is handed to the request without a copy.
- Edge mode no longer holds off pings and API requests while the reconnect inventory syncs. The initial container sync runs as a task owned by its connection, which is cancelled and joined when the connection ends. The initial sync and the periodic refresh are serialized as whole inventory operations, so a slow initial sync can't overwrite newer refreshed state or send its container sync after a refresh's diff; requests are still served from the last committed inventory meanwhile.
- A tunnel drop or client disconnect no longer SIGKILLs a running `docker compose` deploy. The subprocess now gets SIGTERM and up to 30 seconds to stop before it is killed, the per-stack lock stays held until it exits and the whole process group is gone (with `docker compose` v2, Compose runs as a child of the Docker CLI, so the group is signalled, SIGKILLed after the grace period and reaped, not just the CLI process), and the `compose_op` audit record reports outcome `cancelled`.
- Docs analytics events now carry `surface=docs`. The docs export uses basePath `/docs`, `usePathname()` strips it, and every docs pageview and CTA was tagged as an unknown marketing route.
- Analytics on the marketing site and docs now send only from `portwing.codeswhat.com`. Previews, localhost and lookalike hosts no longer initialize PostHog or queue events.
- Audit export cursors now carry a per-process generation, so a cursor saved before an agent restart gets the documented 409 instead of a 200 that silently skips records. Cursors are opaque strings; echo `X-Portwing-Next-Cursor` back as received.
- `api_request`, `compose_op` and `exec_start` audit records now carry `key_id` for Ed25519-authenticated callers (the verified key in Standard mode, the session signing key in Edge mode), in the export buffer, the sink and the export stream.
- The Grype waiver expiry check now reads the config with a real YAML parser (yq), so indentless lists, `package:` before `vulnerability:`, and `#`-leading lines inside a block-scalar reason can no longer hide an `expires:` date. It fails closed when yq isn't installed.

### Security

- Edge mode's WebSocket client moves to gorilla/websocket commit d67f41855da4 (pseudo-version v1.5.4-0.20240701034025) for GO-2026-6278 / GHSA-w67g-5rqw-f597: v1.5.3 generated frame mask keys from a weak PRNG. No tagged release carries the fix yet.
- `golang.org/x/net` moves to v0.63.0 in the agent and in the bundled Docker Compose plugin (now `v5.5.1-portwing.7`) for GO-2026-6860 and GO-2026-6866.
- The auth rate limiter keys IPv6 sources by /64 prefix, so rotating through addresses in one /64 no longer earns a fresh failure budget per address. IPv4 and IPv4-mapped IPv6 stay per address. Once 10,000 sources are tracked, untracked sources are now refused with 429 instead of bypassing the limiter; tracked sources keep working. Shared-secret tokens should be high-entropy; see SECURITY.md.

## [v1.4.3] - 2026-11-21

### Fixed

- Multi-byte UTF-8 characters split across Drydock `dd:container_log_chunk` frames no longer turn into U+FFFD; each stream carries the incomplete tail into its next chunk.
- Non-follow container log reads no longer stop at `REQUEST_TIMEOUT` and return a truncated log as a complete one. They stream like follow reads, and a failure mid-body now aborts the HTTP response or returns an error instead of a clean 200.
- Edge mode readiness now pings the unversioned `/_ping` through the same check as Standard mode and requires a 200, so a daemon that denies the versioned path or answers a non-200 2xx reports the same readiness in both modes.
- Compose deploy `envVars` are now written single- or double-quoted in `.env.drydock`, so `$VAR`, `${X}`, `$$`, inline `#` comments, quotes, backslashes and edge spaces reach the container exactly as sent. A variable name that isn't a plain identifier, or a value with a newline or NUL, is rejected by name.
- A Compose deploy with a bad base64 file (or any other invalid file or variable) is now rejected before anything is written, and files land through temp-file renames instead of in place.

### Changed

- The marketing site and docs footers link back to codeswhat.com.

## [v1.4.2] - 2026-11-21

### Security

- The bundled Compose plugin is rebuilt on containerd 2.3.7 for GHSA-vwhp-8p66-mq4f.

## [v1.4.1] - 2026-11-21

### Security

- Edge mode audit records and warning logs no longer keep the request query string, which can carry build args and `remote=` URL credentials.
- Nonce-cache capacity rejections no longer count against the per-IP auth failure budget, so a busy controller can't lock its own IP out with 429.
- Standard mode no longer forwards the `X-Portwing-Audience` request header to the Docker daemon.
- `scripts/install.sh` now verifies the archive against `checksums.txt` and, when `cosign` is installed, the `checksums.txt` signature before extracting or installing anything. `PORTWING_REQUIRE_SIGNATURE=1` makes a missing `cosign` fatal.

## [v1.4.0] - 2026-11-19

### Added

- Forward container die, oom, stop, start and restart events to Drydock as `dd:container_event` for state alerts, in Standard and Edge mode.

### Changed

- Vulnerability gates now hard-fail on what ships (Go modules and images). Web
  toolchain lockfile findings fail only PRs that change npm dependencies, plus
  scheduled scans.
- Homebrew cask updates are pushed to a `portwing-<version>` branch on
  CodesWhat/homebrew-tap instead of directly to main. The tap opens and
  auto-merges the pull request.
- Website and docs: accessibility fixes (Lighthouse accessibility 1.00), PostHog
  loads after the page, the icon sprite is served as a static file, and new
  checks cover the sitemap, robots.txt and every exported link and CTA.

### Fixed

- Edge mode applies backpressure to bulk streams (Docker streams, exec output, Drydock log chunks) instead of evicting the whole tunnel when the controller reads slower than the source writes; only a controller that makes no progress for 30 s is dropped. Buffered responses over 16 MiB now fail with an error instead of being truncated, and reconnect backoff resets only after a connection stays up for 30 s.
- Drydock-mode SSE sends a `: heartbeat` every 15 s so Drydock's stalled-stream watchdog arms and proxies don't cut idle streams.
- Give each Compose stack a unique project name derived from its `STACKS_DIR`
  directory. Stacks sharing a final directory name (such as `customer-a/v2` and
  `customer-b/v2`) used to share a project, so `up` or `down` with
  `--remove-orphans` on one removed the other's containers. A top-level `name:`
  in the stack's Compose file is still honored, and stacks already running under
  the old directory-name project are adopted rather than orphaned.

## [v1.3.0] - 2026-11-17

### Added

- Optional native Standard-mode client-certificate verification through
  `TLS_CLIENT_CA`, with existing request authentication preserved.
- Dedicated client-certificate credentials for the local healthcheck when mutual
  TLS is enabled; keep server-leaf verification and fail on incomplete credentials.

### Fixed

- Emit each capability once in Standard info and Edge hello while preserving
  case-sensitive values and first-seen order, including managed rotation.
- Website and docs analytics honor Do Not Track and Global Privacy Control,
  and report CLS, INP and short-visit web vitals at page hide.

### Changed

- Removed the picomatch GHSA-fc5q-39xc-vjpf waiver after GitHub withdrew the advisory.
- Pin the ClusterFuzzLite build and run containers by digest, preserving upstream
  runtime environment defaults, corpus destinations and job permissions.
- Raise the audit/auth mutation efficacy floors and banner mutator-coverage floor
  from seven qualified measurements. Package source is unchanged since the latest
  measurement. Timeouts remain unkilled, and other package floors are unchanged.

## [v1.2.2] - 2026-11-13

### Fixed

- Keep the Drydock watcher name `docker` when `dd.watch` is `true` or `false`,
  and preserve the label for controller monitoring policy (#489).

## [v1.2.1] - 2026-11-13

### Security

- Build Portwing and Compose with Go 1.27.4 to include the net/http fix for
  GO-2026-6859 (CVE-2026-97054).
- Bound Compose request-path metadata lookups to the configured stacks root
  and omit symlink targets from validation errors. Absolute symlink aliases
  are rejected consistently with rooted file access.
- Update optional Prometheus observability examples to digest-pinned 3.16.0 for
  upstream security fixes.

### Fixed

- Enforce numeric mutation floors for the logging package after URL redaction
  introduced measurable mutants.

- Keep credentials in controller URLs out of startup, reconnect and audit output.
- Route only the exact Edge Compose endpoint to the Compose manager, and preserve
  known update kinds in Drydock container syncs.
- Close failed SSE subscriptions so the next client can start a fresh subscription.
- Keep ordinary audit reads out of export counters.
- Skip unsupported mutation floor proposals when timeout verdict counts are missing,
  reject survivor records with missing source files, and retain measured survivors
  when the producer leaves the timeout count unknown.
- Serialize internal symlink aliases of the same Compose stack and reject
  aliases outside the configured stacks directory before running Compose.
- Retain multiple large quality-history measurements within a bounded byte budget.
- Stop the Renovate protection helper on failed, ambiguous or malformed ruleset
  lookups and failed post-update verification.
- Check the final effective Docker healthcheck and exercise the production
  ClusterFuzzLite linker-wrapping flag on Linux.
- Keep dependency review off deleted-branch push events and name the actual
  emitting script in nightly fuzz error reports.
- Clarify enrollment storage-failure behavior and verify restart/retry boundaries.
- Keep the pinned CI browser image aligned with the updated Playwright package.
- Clarify required Edge-mode signing keys, optional controller capabilities and
  the JSON-only fallback for controllers without binary-response support.
- Correct the fuzzing guide: saturated targets replay nightly and are excluded
  from the monthly matrix.
- Align current docs with runtime log-window bounds, diagnostic compatibility
  warnings, static image contents and the optional Sockguard boundary.
- Correct the deferred ML-DSA note's runtime prerequisites and reproduction
  recipe; leave TLS interoperability and historical build provenance unverified.

## [v1.2.0] - 2026-11-07

### Security

- Keep bare IPv4-mapped addresses in `TRUSTED_PROXIES` scoped to one IPv4 host.
  Previously, appending `/32` to the mapped IPv6 literal trusted `::/32` instead,
  affecting forwarding-header identity and enrollment transport checks.

- Pin optional Sockguard images to [v2.4.6](https://github.com/CodesWhat/sockguard/releases/tag/v2.4.6)
  for the compression advisory while retaining the audited preset allowlists.

- Build all container architectures from Alpine certificates/metadata and
  statically linked Portwing, Docker and Compose clients. This removes the
  glibc runtime package affected by CVE-2026-84243. Keep non-root execution,
  shell-free HTTP/TLS health checks and HIGH-severity image scan gates.
- Build Compose with `klauspost/compress` v1.20.2 to fix GO-2026-6865
  (CVE-2026-116591), and verify the module version linked into each image.

- Refuse plaintext Model C enrollment with HTTP 403
  before reading the bootstrap credential. Native TLS is accepted, as is a
  single `X-Forwarded-Proto: https` value from a direct peer in `TRUSTED_PROXIES`.
  Configure the proxy to overwrite that header and keep the backend private.
  This is a security exception to the stable HTTP behavior: deployments that
  enrolled over HTTP in v1.1.x must configure TLS or a trusted TLS proxy, or set
  `ALLOW_INSECURE_ENROLLMENT=true` for trusted local testing. The default is false;
  refusal leaves the one-use credential available for a secure retry.

### Fixed

- Parse digest-pinned image references without putting the digest into registry
  lookup names or tags, including containers updated by Drydock 1.7.
- Keep inline script text out of CSP attribute detection and recognize whitespace
  around external script `src` attributes.
- Sync a newly created enrollment keys file's parent directory before reporting
  success. Existing keys files still need only file write permission.
- Reject empty or malformed gosec reports instead of counting them as zero findings.
- Preserve raw TTY log bytes and large frame payloads, and report truncated
  multiplexed headers as errors.
- Keep reporting signature-lock storage failures until a retry succeeds,
  including when the state directory is removed. In-memory downgrade
  protection remains in place.
- Correct authentication guidance for minimum signature versions,
  shared-credential fallback and v3 first contact.

## [v1.1.2] - 2026-11-05

This patch release prevents signature-lock CLI ownership changes and clarifies
MCP credential authority, authentication modes and deployment costs. The wire
protocol remains `portwing/1.0` and `DrydockCompat` 1.4.0.

### Security

- Pin optional Sockguard images to 2.4.5 while retaining the audited preset
  allowlist. This fixes the signed-numeric-UID root-policy bypass described in its
  [release notes](https://github.com/CodesWhat/sockguard/releases/tag/v2.4.5).

### Fixed

- Refuse signature-lock clears under a different Unix UID from the lock file
  owner, before writing state or opening the audit log. Preserve `fsGroup`
  volume support and avoid creating sidecars on empty clears.
- Report inaccessible signature-lock state as an error and keep absent-key
  clears free of ownership checks and file writes.
- Keep the terminal replay labeled with its recorded v1.0.0 output instead of
  substituting the current release version into historical replies.

### Changed

- Clarify that read-only MCP tools use credentials that also authorize the
  mutating Docker proxy, including in the website and README summaries.
- Distinguish Standard-mode request signing and shared credentials from the
  Edge signed hello, and identify Sockguard as a separate optional policy layer.
- Separate Portwing's software license fee from operator deployment costs and
  sponsorship funding for project upkeep.

## [v1.1.1] - 2026-11-03

This patch release hardens version 3 signature handling after a security review
and fixes the website 404 page. The wire protocol is unchanged (`portwing/1.0`,
`DrydockCompat` 1.4.0).

### Security

- Controllers should pin version 3 per agent once it works. Signature
  verification still accepts version 2 and legacy signatures until a key signs
  version 3, so a controller that doesn't pin leaves that downgrade window
  open. The docs and the test vectors' contract note now say so.
- A nonce is only forgotten once both the wall clock and the monotonic clock
  have passed the replay window, so a clock step in either direction can't
  drop it while its timestamp is still valid.
- Deleting `signature-locks.json` while the agent is running no longer drops
  the downgrade locks. The agent keeps the locks it already loaded.
- Timestamp skew and replay are now checked after the signature verifies, so
  an unsigned request can't probe them. A non-numeric timestamp now returns
  `invalid-signature` instead of a timestamp error.
- `docker login` through the agent refuses a registry server that starts with
  `-` and passes `--` before it, so the value can't be read as a flag.

### Fixed

- The website serves its 404 page for missing paths on the filesystem, and
  `/404` itself now answers with a 404 status.
- Version 3 requests from a key that's already locked no longer take the file
  lock and re-read `signature-locks.json` on every request.

### Changed

- Non-major npm dependency updates.
- CI egress now allows the Docker Hub blob hosts on S3 so image pulls in
  workflows don't get blocked.
- Small standard library cleanups in the Go code.

## [v1.1.0] - 2026-11-02

This release adds audience-bound Ed25519 request signatures (version 3).
Version 3 needs Drydock 1.9 or later on the controller side. The images
pre-create a writable `/data/credentials`, so v3 works without a volume, but
the agent ID and downgrade locks don't survive container recreation. Mount a
volume at `/data/credentials` to make v3 persistent. The shipped Compose and
Kubernetes examples already do. A `read_only` root without the volume gives
`state-not-writable`, and a set `AGENT_ID` must match `^[a-z0-9-]{1,64}$` or
the agent reports `agent-id-not-v3-compatible`. In both cases it keeps
accepting version 2 and legacy signatures as before.
The wire protocol is unchanged (`portwing/1.0`, `DrydockCompat` 1.4.0). The
planned TLS-only enrollment is not part of this release.

### Added

- Ed25519 request signature version 3 binds a signature to one agent. The
  canonical bytes are `portwing-sig-v3`, the agent ID, then the version 2
  fields, selected by `X-Portwing-Signature-Version: 3`. A version 3 signature
  never verifies as version 2 or legacy and the reverse. An optional
  `X-Portwing-Audience` header makes a wrong audience report
  `audience-mismatch`. Requires Drydock 1.9 or later; version 2 and legacy
  stay accepted until a key signs version 3.
- The agent ID is now stable. It is generated once (32 lowercase hex
  characters) and stored in `agent-id` under the new `STATE_DIR` (default
  `KEY_ROTATION_DIR`, then `/data/credentials`). `GET /_portwing/info` returns
  it as `agentId`, and Edge mode's `hello.agentId` is the same value.
- `SIGNATURE_MIN_VERSION` (`1`, `2` or `3`, default `1`) refuses lower
  signature versions for every key.
- `portwing signature-lock list` and `clear <keyID>|--all` remove a key's
  downgrade lock, for example after rolling a controller back. Changes are
  audit-logged as `signature_lock` events and a running agent picks them up
  without a restart.
- `GET /_portwing/info` reports `v3` (and a `v3Reason` when false) so a
  controller knows whether to sign version 3. The agent refuses version 3, and
  keeps accepting version 2 and legacy, when `AGENT_ID` is outside
  `^[a-z0-9-]{1,64}$` (`agent-id-not-v3-compatible`) or when there is no
  `AGENT_ID` and no persistent state directory (`agent-id-not-persistent`), or
  when the state directory cannot hold the downgrade locks
  (`state-not-writable`). Each is logged at startup, at info level unless
  `SIGNATURE_MIN_VERSION=3` is set. These reasons, and `audience-mismatch`, are
  returned only to a caller whose signature verified; a forged signature always
  gets `invalid-signature`. A lock that could not be written is retried on
  every later request.
- The shipped Compose and Kubernetes examples, the README and the docs
  snippets mount `/data/credentials` so the default deployment gets version 3.
- Shared v3 test vectors in `internal/auth/testdata/signature-v3-vectors.json`
  for controllers to verify against.

### Changed

- Without `AGENT_ID` the agent ID is now generated once and kept, instead of
  being a new random UUID on every start. Any `AGENT_ID` accepted before is
  still accepted.
- The controller-assisted rotation endpoints accept signature version 3 as
  well as version 2.

### Fixed

- Missing website paths on Vercel now reach the site's 404 page. The generated
  routing config now has the resource phase with a bare 404 route between the
  filesystem phase and the error route, which the v1.0.4 change missed.

### Documentation

- The README edge Compose snippet includes `group_add` and `DOCKER_SOCK_GID`.
- The authentication docs cover `keygen -pub-from` and where the
  `authorized_keys` line ends up, and the audit docs describe the
  `key_rotation` event.
- The website roadmap credits the v0.1 to v0.5 items to the releases that
  shipped them, and Arcane's agent Prometheus support is marked in the
  comparison matrix.
- Release wording in the README, roadmap, compatibility page and website now
  holds both before and after a release is published.
- The docs for the v1.0 line are archived at `/docs/v1.0/...`, and the
  unversioned docs now describe v1.1.

### Security

- Close cross-agent replay of Ed25519-signed requests: a request captured for
  one agent no longer verifies on another that trusts the same key once the
  controller signs version 3.
- Once a key verifies a version 3 request its version 2 and legacy signatures
  are refused (`signature-locked`), so a captured older-format request cannot
  be used against it. The lock is stored per key ID and survives restarts. The
  lock and `SIGNATURE_MIN_VERSION` are only reported after the signature
  verified.

## [v1.0.4] - 2026-11-02

This release fixes the website 404 page and pins the deployment examples to
Sockguard 2.4.2. The agent binary and container images have no functional
changes since v1.0.3.

### Fixed

- Missing website paths on Vercel now serve the site's 404 page instead of the
  platform's generic NOT_FOUND response. The generated routing config was
  missing the filesystem phase before the error route.

### Changed

- The website now gets browser checks in Chromium, Firefox and WebKit on
  every pull request.
- The docs use more of wide screens: the layout is 1600px wide instead of 1240px
  and the article column can grow to 900px.
- The docs header no longer carries Compare. It stays in the docs footer and
  on the website.
- The docs theme toggle moved from the header to the bottom of the sidebar,
  including the mobile drawer.

### Security

- Pin the deployment examples to Sockguard 2.4.2, which tightens exec-session
  inspection visibility, image environment redaction and Podman engine
  identification. The bundled presets are unchanged from 2.4.1.

## [v1.0.3] - 2026-11-02

This release updates the website and documentation only. The agent binary and
container images have no functional changes since v1.0.2.

### Changed

- The website home and compare pages have a new design, and the site has a
  proper 404 page. The page follows your system light or dark setting until you
  pick one yourself.
- The documentation site has a new look, including a mobile-friendly sidebar.
  Archived version pages now point their canonical links at the current docs.
- The star chart is now the hosted Star History embed in the README and on the
  website home page, following the site's light/dark toggle, instead of committed
  SVGs refreshed by a workflow. The refresh workflow and its checks are removed.
  The home page now loads the chart image from `api.star-history.com`, which the
  page's CSP allows for that route only.
- Roadmap and internal audit notes now match the v1.0.2 release wording.

### Added

- The website publishes a `security.txt` file under `/.well-known/` with the
  security contact.

## [v1.0.2] - 2026-10-31

### Fixed

- Synchronize controller capability negotiation with delayed requests from a
  previous Edge tunnel, preventing a data race during reconnects.

### Security

- Pin the deployment examples to Sockguard 2.4.1 and sync its released presets.
  The exec bundle labels the proxy `com.sockguard.exec=deny`, preventing exec
  into it in enforce mode, including with custom proxy images.
- Close rejected, unauthenticated HTTP/1 connections before an unread request body
  can keep them draining indefinitely. Covers missing Ed25519 credentials and
  missing or invalid bearer credentials, including chunked request bodies.
  HTTP/2 rejections stay stream-scoped so other requests can reuse the connection.
- Warn at startup when Standard-mode enrollment is armed without native TLS.
  Configure TLS or keep the HTTP listener private behind a TLS-terminating proxy.

### Deprecated

- Plaintext HTTP enrollment is deprecated. Starting in v1.1, enrollment will
  require TLS, either directly or through a trusted proxy reporting HTTPS,
  unless `ALLOW_INSECURE_ENROLLMENT` explicitly opts in. This release only warns;
  the opt-in setting is planned for v1.1 and is not available yet.

## [v1.0.1] - 2026-10-29

### Fixed

- Enrollment no longer needs write access to the directory holding
  `AUTHORIZED_KEYS`. v1.0.0 returned 500 for every correct enrollment when only
  the file was writable. The burn is now recorded as a comment line in
  authorized_keys; a `.enrolled` file written by v1.0.0 is still honoured.

## [v1.0.0] - 2026-10-29

### Changed

- v1.0.0 is the first stable release. The guarantees in
  [STABILITY.md](STABILITY.md) now apply under semantic versioning.
- v1.0.0 is the first stable release under the MIT license. v0.9.x and earlier
  remain AGPL-3.0.
- The stable container `latest` tag and the Homebrew cask move to 1.0.0. The
  v0.9.x line is no longer supported.
- Update posthog-js to 1.438.18.

### Fixed

- Audit a failed managed-credential write during Standard-mode key rotation
  as `error` instead of `denied`. Rejected requests remain `denied`, matching
  Edge mode.

### Security

- The enrollment token is now burned durably through a
  `<AUTHORIZED_KEYS>.enrolled` marker, so a used token no longer enrolls a key
  after a restart. Agents upgraded with an existing enrolled key and the token
  still set stay disarmed and log a warning.
- Client IP resolution behind `TRUSTED_PROXIES` now merges every
  `X-Forwarded-For` header line, parses `ip:port` and `[v6]:port` hops, ends
  the walk at an unparseable hop (using the direct peer), and canonicalizes
  addresses so IPv4-mapped IPv6 shares a bucket with IPv4. Before, a forged
  first header line or an `ip:port` hop could pick the address that keys the
  auth and enrollment rate limiter and the audit actor. Affects deployments
  with `TRUSTED_PROXIES` set.

### Documentation

- Note that Standard-mode Ed25519 signatures don't name the target agent, so a
  captured request can be replayed against another agent that trusts the same
  key within the skew window. Use TLS and per-agent controller keys.
- Warn that the edge-with-exec bundle lets exec target any container,
  including the sockguard proxy, which can step outside the allowlist.

## [v1.0.0-rc.2] - 2026-10-24

### Added

- Opt-in controller-assisted Ed25519 key rotation with Drydock
  v1.8.0-rc.1 or later on the v1.8 line. Standard mode stages a successor,
  proves its private key and then retires its predecessor. Edge mode generates
  the replacement on the agent and proves it with a fresh signed hello before
  retiring the old key.
- `KEY_ROTATION_DIR` enables private, durable managed credentials without
  rewriting deployment-owned bootstrap files. Rotation supports restart
  recovery, abort and retry; status and audit records expose public key IDs.
  See [compatibility](COMPATIBILITY.md#controller-assisted-rotation) for peer
  minimums and artifact verification.

### Security

- Build Portwing and the bundled ARMv7 Compose client with Go 1.27.3,
  including the crypto/x509 fix for GO-2026-6809. Update x/crypto to v0.58.0.
  The ARMv7 Docker CLI moves to 29.9.2, built with patched Go 1.26.10.
- Refresh the web lockfile to include patched Next.js, DOMPurify, fast-uri,
  Puppeteer and Zod dependencies, with no npm audit findings.
- Refresh the digest-pinned Go, Alpine, Wolfi and ClusterFuzzLite base images.

### Fixed

- Reference each workspace's direct PostCSS dependency from its overrides so
  Renovate can update the version without an EOVERRIDE lockfile failure.
- Align the fuzz artifact contract with updated upload/download action SHAs.

### Changed

- Update pending non-major npm dependencies and SHA-pinned GitHub Actions.
- Identify the RC2 managed-rotation peer minimums in current operator docs and
  API metadata. The v0.9 stable channel remains supported during evaluation.

## [v1.0.0-rc.1] - 2026-10-16

### Changed

- Portwing is now licensed under the MIT License, starting with this release.
  `LICENSE` is the standard MIT text and `NOTICE` carries the project
  copyright. v0.9.26 and every earlier release stay under AGPL-3.0.
- Refresh the competitive review against current primary sources, including
  authentication, socket filtering, telemetry, and release evidence.
- Archive the final v0.9 documentation from its release tag and label the live
  documentation as v1.0.
- Accept explicit RC versions in the release workflow and metadata checks.
  Candidate homepage and current-docs install examples pin the RC image.
  The stable image and Homebrew channels stay on the stable release.
- Validate complete active image references in deployment examples, so a
  commented correct image cannot hide an untagged or suffixed active image.

## [v0.9.26] - 2026-10-15

### Security

- Update the ARMv7 Docker CLI to 29.9.1, built with Go 1.26.9, and rebuild
  Compose with x/net 0.60.0. These versions include the Go and HTTP/2 security
  fixes missing from the bundled clients in v0.9.25.

### Fixed

- The ClusterFuzzLite build now waits for Go's coverage registration before
  starting libFuzzer. The weekly batch could crash during startup before
  executing any inputs because the two initializers raced.

### Changed

- The example Compose and Kubernetes files now pin the release version of the
  Portwing image instead of `latest`.

## [v0.9.25] - 2026-10-09

### Security

- Update the Go toolchain and builder images to 1.27.2, which fixes 13
  standard-library advisories: GO-2026-6599, GO-2026-6600, GO-2026-6603,
  GO-2026-6604, GO-2026-6605, GO-2026-6607, GO-2026-6608, GO-2026-6609,
  GO-2026-6610, GO-2026-6611, GO-2026-6612, GO-2026-6613, and GO-2026-6617.
  `govulncheck` reported ten of them as reachable from Portwing's code on Go
  1.27.1, which v0.9.24 was built with.
  The lint script moves to golangci-lint v2.14.0, because v2.13.2 cannot read
  the export data Go 1.27.2 writes.

### Changed

- The documentation source moved to `docs/content/docs/current/`. Every
  published `/docs/...` URL is unchanged. This prepares for archiving each
  release line's docs at `/docs/vX.Y/` from v1.0.

## [v0.9.24] - 2026-10-08

### Fixed

- A typed exec start on the edge whose bring-up panics is now handled as a
  failed start. It writes the same `api_request` record (outcome `error`,
  method `exec_start`), closes the session along with any daemon connection it
  had opened, and sends the controller an `exec_end` unless the controller's
  own `exec_end` or a tunnel drop already ended the session. The panic used to
  be logged and nothing else, so there was no record and the session held its
  exec slot until the controller ended it or the tunnel dropped.
- A typed exec start that fails after the controller's own `exec_end` already
  ended it no longer sends an `exec_end` back. A start cancelled between the
  two daemon calls already sent none.
- A typed exec start whose bring-up panics still ends as a failed start when
  the cleanup for that panic panics too. A second panic while closing the
  daemon connection or writing the record used to stop the cleanup there, which
  left the session open on its exec slot and the controller without an
  `exec_end`.
- A failed typed exec start whose `api_request` error record panics while it
  is being written gets the record on the retry. The first attempt used to
  count as written, so the retry wrote nothing and the session closed with no
  error record. A write that completes still can't be followed by a second.
- A live typed exec session whose read loop panics now ends the way one whose
  read fails does. The controller gets an `exec_end` with the reason
  `exec session failed: internal error`, unless its own `exec_end` or a tunnel
  drop already ended the session, and the session is closed. It used to be
  closed with nothing sent, so the controller kept a session the agent had
  dropped. A panic while the read loop closes the session is contained too. It
  used to take the agent down.
- A typed exec session whose input writer panics is now closed, which frees
  its exec slot and has the read loop send the controller its `exec_end`. The
  panic used to be logged and nothing else, so the session stayed open with
  stdin dead.
- A panic inside the Docker exec start after the daemon socket was dialled now
  closes that connection before it carries on to the caller. The connection
  used to stay open until the garbage collector got to it.
- The website comparison data now sticks to primary sources. The Watchtower
  and Diun rows both document Prometheus metrics, so that row is a tie. Where
  a competitor's MCP or Portainer's Prometheus support isn't documented, the
  matrix says "not documented" instead of "no". The image size is the measured
  compressed size, and the BuildKit Sockguard profile is off the roadmap
  because it already shipped.
- The ROADMAP's Renovate claim is corrected, and the README follows the same
  section layout as Drydock's, with the reference material linked from the
  docs site.

## [v0.9.23] - 2026-10-07

### Added

- **`ALLOWED_ORIGINS` lists the browser origins Portwing accepts.** A
  comma-separated list of exact origins (`scheme://host[:port]`), empty by
  default. Each entry must be `http` or `https` with a host and no path, query,
  fragment or userinfo, and `*` or anything else stops startup with an error
  naming the entry. IP hosts must be written the way a browser sends them
  (`http://127.0.0.1:3000`, not `http://127.1:3000`). Scheme and host match
  case-insensitively and the port matches exactly once the default is filled
  in. It applies in standard mode and to edge mode's operations listener. It
  doesn't turn on cross-origin fetch: Portwing sends no `Access-Control-*`
  headers and doesn't answer `OPTIONS`, so an allowlisted origin is for a
  same-origin reverse proxy or a WebSocket client.
- **`ALLOWED_HOSTS` names the extra hostnames an unauthenticated Portwing
  accepts in the `Host` header.** A comma-separated list of bare hostnames,
  empty by default, matched case-insensitively with the request's port and one
  trailing dot ignored. An entry with a scheme, port, path, userinfo or
  wildcard stops startup. IP addresses, `localhost` and single-label names such
  as a Compose service name are always accepted.

### Changed

- **`exec_start` audit records now say whether the exec was admitted.** A
  start that took an exec slot is recorded `allowed`, as before. A start the
  exec session limit turned away is recorded `denied`, and on the edge so is a
  raw exec request refused by the request cap or the streamed-body cap, and a
  typed `exec_start` with a missing or duplicate exec ID. Each attempt that
  reaches the admission decision writes one record, there and before anything
  reaches the daemon; a streamed-body start dropped during reassembly never
  gets that far and writes none. Field names are unchanged, so readers of `/_portwing/audit` and
  `/_portwing/audit/export` only see `outcome` take a value it already takes on
  other events. A typed exec start on the edge that fails, or is cancelled by
  the controller's `exec_end` or a tunnel drop before it comes up, now also
  writes an `api_request` record with outcome `error` and method `exec_start`.
  A standalone upgraded exec whose daemon dial or response fails records the
  502 or the daemon's status on its `api_request` record instead of 200, and
  the request metrics count it under that status too.

### Fixed

- A streamed-body exec start refused by the concurrent streamed-body limit now
  gets an `exec_start` record, outcome `denied`. It used to leave none.
- A request the edge handler rejects as an invalid path, such as
  `%2Fexec/x/start`, no longer gets an `exec_start` record when a request cap
  turns it away. The cap sites now apply the same path check the handler does.

### Security

- **A request whose `Origin` header isn't allowlisted is now rejected with 403
  before authentication, on every route.** That covers writes, WebSocket
  upgrades, MCP calls and any other cross-site request, including `null`, an
  unparseable value, and a repeated header. Both MCP revisions require the
  check. A request with no `Origin` header is not affected, which is what the
  Docker CLI, Drydock's agent client, curl and most MCP clients send. Some
  WebSocket libraries do set one (Python `websocket-client`, which docker-py
  uses for `attach_socket(ws=True)`, and `golang.org/x/net/websocket`), and
  they need their origin in `ALLOWED_ORIGINS`. An `Origin` equal to the request
  `Host` is not allowed automatically. Edge mode's unauthenticated operations
  listener (health, readiness, metrics and audit export, loopback on port 3000
  by default) gets the same check. Each rejection is logged as a WARN, sampled
  to five lines per ten seconds per listener, and counted as a 403 in the
  request metrics. Standard mode also writes a `denied` `api_request` audit
  record; the edge operations listener writes none, so a page firing rejected
  requests can't push real records out of the audit ring.
- **An unauthenticated Portwing now rejects a request whose `Host` header is
  not an IP address, `localhost`, a single-label name, or listed in
  `ALLOWED_HOSTS`.** After DNS rebinding a page's GET and HEAD requests are
  same-origin and carry no `Origin`, so the Origin check alone couldn't stop a
  rebound page reading the container list, logs, archives, audit records and
  metrics. The `Host` header is the one thing that page can't change. It
  applies when no `TOKEN`, `TOKEN_HASH` or `AUTHORIZED_KEYS` is set
  (`ALLOW_UNAUTHENTICATED=true`) and always on edge mode's operations listener.
  With authentication on it doesn't apply, because a rebinding page can't
  present the credential. **Behaviour change:** an unauthenticated Portwing
  reached by a dotted hostname, such as `portwing.internal.example` for a
  Prometheus scrape of the edge listener, now needs that name in
  `ALLOWED_HOSTS`. The Docker healthcheck, `portwing healthcheck`, IP-address
  targets and Compose service names are unaffected, and a request with no
  `Host` header at all (an HTTP/1.0 health checker probing by IP) is accepted.
  The rejection body is the same as the Origin check's. The check stops a
  remote page that rebinds a public domain; it can't help against an attacker
  who controls the victim's DNS search suffix or local name resolution
  (single-label names pass), or behind a reverse proxy that rewrites `Host` to
  the upstream address, and the unauthenticated health routes stay readable
  with auth on.

## [v0.9.22] - 2026-10-04

### Added

- **The MCP server speaks protocol revision 2026-07-28 as well as
  2025-11-25.** A request whose `params._meta` carries
  `io.modelcontextprotocol/protocolVersion`, or whose `MCP-Protocol-Version`
  header is `2026-07-28`, is handled statelessly under that revision:
  `server/discover` answers with the supported versions and capabilities,
  every result carries `resultType` and the server's identity in `_meta`,
  `tools/list` and `server/discover` carry `ttlMs: 3600000` and
  `cacheScope: "public"`, and the `MCP-Protocol-Version`, `Mcp-Method` and
  `Mcp-Name` headers are checked against the body. Errors use the revision's
  codes and HTTP statuses: `-32020` for a header mismatch and `-32022` for an
  unsupported version, both on 400, and `-32601` on 404 for `ping`,
  `initialize` and any other method the revision doesn't define. Every other
  request takes the 2025-11-25 path, which answers exactly as before.
- **All five MCP tools carry tool annotations**, on both revisions:
  `readOnlyHint: true`, a display `title`, and `openWorldHint`, which is
  `true` only for `container_logs` because its text comes from the workload.
- **`container_logs` output is bounded and says when it was cut.** Docker's
  `tail` limits how many lines come back but not how long they are, so the
  tool now keeps the newest lines that fit in 500 lines and 256 KiB, and reports
  `truncated: true` when it dropped any or cut an oversized line. Memory use
  while decoding is bounded the same way.

### Changed

- `tools/list` encodes its tool definitions once per process instead of on
  every call, which takes the 2025-11-25 request from 85 allocations to 40
  even with the new annotations. Encoding once produces the same bytes as
  encoding per request.

### Fixed

- Edge mode now rejects a request path that doesn't start with `/`. The Docker
  client glued the API version and the path together with no separator, so a
  path like `.0/exec/<id>/start` reached the daemon as
  `/v1.44.0/exec/<id>/start`, which it routes to exec start, while the agent's
  exec and stream checks never saw it as one. The client now refuses such a
  path before any network call and the controller gets an error for the request
  ID. The standalone proxy only treats POST as an exec start.
- Every exec start through the Docker proxy is now audited and counted against
  the exec session limit. Only a start that carried a WebSocket upgrade was
  treated as an exec, so `docker exec -d` (a `{"Detach":true}` body with no
  upgrade) and an attached start sent without an upgrade were forwarded with
  just the generic API request record, and they ignored `MAX_EXEC_SESSIONS`.
  They now write the same `exec_start` record and are refused with the same
  503 when the limit is full. A detached start holds its slot until the
  daemon answers and an attached one until its stream ends. The decision uses
  the route only, so the request body is forwarded untouched. Edge mode had
  the same gap for an exec start sent as a plain request message instead of a
  typed `exec_start`. It now writes the same record and counts against the
  same 100 session cap as typed exec sessions, and is refused with an
  `agent busy: exec session limit reached` error when the cap is full. The
  record carries the request path in `container`, as the standalone proxy's
  does, and a start turned away by the concurrent request limit is recorded too.
- Edge mode now honours `HTTPS_PROXY`, `HTTP_PROXY` and `NO_PROXY` for the
  outbound WebSocket connection to the controller. The dial ignored them, so a
  host behind a corporate egress proxy could not connect. The Docker socket
  client and the `portwing healthcheck` probe still ignore the proxy variables.
  The proxy URL must be `http://` or `socks5://`; an `https://` proxy URL is
  rejected with an error that says so.
- Match Docker API paths the way the daemon routes them. The daemon's router
  accepts any run of digits and dots as the version prefix, so `/v1.47.0/`,
  `/v1/` and `/v./` are routed like `/v1.47/` (whether the version is then
  supported is decided after routing), but Portwing only recognised
  `MAJOR.MINOR`. It also matched names without a slash, where the daemon
  accepts any name, such as a linked container `webapp/db`. Exec start and
  attach under those spellings skipped the exec audit record and exec session
  limit, and stats and push skipped the stream session limit. Portwing now
  classifies on the decoded path with the daemon's prefix and name shapes, so
  encoded spellings such as `/containers/x/%73tats` are covered too, and
  `attach/ws` is treated as a stream and a hijack. This affected Portwing's own
  audit and session limits only. Sockguard still denies these paths when a
  preset is in front.
- Return the daemon's redirect for an unclean path instead of following it. The
  daemon answers a doubled slash or a dot segment with a 301 to the cleaned
  path. Portwing followed it after classifying the unclean request, so a stats
  stream could skip the stream session limit. The caller now gets the 301 and
  its retry is classified on its own path.
- Forward a `#` in the query to the daemon. Portwing rebuilt the outbound URL
  from a string, which read everything after `#` as a fragment and dropped it,
  so the daemon could see a different query than the one Portwing classified,
  for example without a `stream=0`. This applied to the proxy, exec and attach
  upgrades, and edge-mode requests.

## [v0.9.21] - 2026-10-02

### Security

- Rebuild ARMv7's Compose 5.5.1 with containerd 2.3.6 as `v5.5.1-portwing.2`
  for GHSA-pg57-6jwg-q645 (medium). The amd64 and arm64 images already carry
  containerd 2.3.6 through Wolfi's 5.5.1-r2 Compose package as of v0.9.20.

### Changed

- Retire the Grype suppressions for `github.com/docker/docker`,
  `google.golang.org/grpc` v1.83.0 and Compose's `x/crypto` v0.54.0. None of
  them matched anything in the published v0.9.20 images any more, so scan
  results are unchanged.

## [v0.9.20] - 2026-10-02

### Security

- Update the docs and website builds to Next.js 16.3.6 for GHSA-vcvr-r3jv-pc5j
  and DOMPurify 3.4.16 for GHSA-p98j-92pf-mc4p. Both sites are static exports
  that don't use `next/og`, so the published sites were not exposed.

### Changed

- The MCP handler checks request ids and method names without decoding them a
  second time, which removes 11 allocations per request. Accepted and rejected
  requests are unchanged.
- `Dockerfile` and `Dockerfile.dev` declare their `HEALTHCHECK` in exec form.
  The probe itself is the same. Release images are unaffected; they use the
  built-in `portwing healthcheck` probe.

### Fixed

- The competitive landscape docs page no longer links to a file that was
  removed from the repository.

## [v0.9.19] - 2026-09-13

### Security

- Build ARMv7's Compose 5.5.1 with containerd 2.3.5 as `v5.5.1-portwing.1`,
  remove BusyBox from that runtime, and use Portwing's built-in Go probe for
  image health checks. HTTPS probes require the server certificate to match
  the configured `TLS_CERT` leaf certificate.

### Changed

- Publish releases automatically after source and CI verification, without a
  manual Production environment approval. Release tag restrictions and branch
  review requirements remain in place.

## [v0.9.18] - 2026-09-12

### Security

- Refresh the Wolfi runtime base for patched glibc 2.44-r6 and Docker Compose
  5.5.1-r1, which updates its embedded containerd dependency.
- Replace ARMv7's older Alpine Docker clients with pinned official Docker CLI
  29.8.0 and Compose 5.5.1 binaries, retain Alpine distribution metadata for
  scanning, and use BusyBox's HTTP/TLS health checker. The rebuilt image clears
  Critical/High findings, so ARMv7 now uses the same release scan gate as the
  other platforms. Four Medium matches remain in bundled tools.

### Fixed

- Release pending Edge request-body buffers immediately when the controller
  sends a `request-cancelled` error. Canceled partial uploads never reach Docker;
  older agents retain their existing idle-timeout cleanup.

### Changed

- Update the Go toolchain and builder images to 1.27.1, x/crypto to 0.57.0,
  web dependencies, and pinned GitHub Actions.

## [v0.9.17] - 2026-09-08

### Fixed

- Health, enrollment, and authentication-capacity responses bound unread request-body cleanup,
  preventing connections from waiting indefinitely after the handler returns.
- The audit buffer bounds and copies request-derived display fields, keeping
  long paths, Compose fields, exec identifiers, and shared request-line allocations
  from exhausting retained memory.
- Docker stats and named image-push endpoints use streaming transport in both
  modes. Explicit `stats?stream=false` requests retain the normal request timeout.
- Interrupted Standard-mode Docker downloads abort the downstream response
  instead of presenting a truncated archive as a completed transfer.
- Unary Edge responses reject Docker body-read failures and record an error
  audit outcome in both base64 and legacy response modes.
- Compose applies environment updates when unchanged Compose files are omitted
  from the request.
- Canceled Compose requests stop waiting for a stack lock and cannot write stack
  files after their canceled wait eventually acquires the lock.
- Paused and restarting containers retain their specific status even when
  Docker also marks them running, and status transitions emit inventory updates.
- Edge reconnects clear the previous controller's polling override before
  applying the new welcome or falling back to configured defaults.
- Slow inventory refreshes no longer delay periodic Edge metrics and pings.
- A full Drydock handler pool rejects additional work promptly, preserving
  control-message handling and balanced log-admission cleanup.
- OpenRC services export all configured settings, including private-key and
  file-authentication paths, instead of only the original five variables.
- Edge Docker response streams write their audit outcome when the body ends;
  truncated streams record `error` instead of an early `allowed` result.
- A full nonce cache reports `nonce-capacity` in auth response headers and
  metrics, distinguishing capacity pressure from replays. Expiry uses insertion
  order, avoiding a full-cache scan for each rejected request.
- Edge readiness checks share the bounded, cached Docker probe used by Standard
  mode, preventing concurrent operations requests from opening one ping each.
- Duration environment variables reject malformed, negative, and overflowing
  values at startup. Request timeouts and reconnect delays still accept zero;
  heartbeat, polling, welcome, and clock-skew settings require positive seconds.
- Container renames now emit an update immediately, and reordering Docker's
  listed names no longer invalidates the inspect cache. The OpenAPI container
  error schema no longer declares an unused timestamp field.
- **A truncated Docker response stream no longer reports itself as complete.**
  The edge agent's response relay ended every stream with `reason: "complete"`,
  including the ones that ended on `io.ErrUnexpectedEOF`, a dockerd that died
  mid-pull, or a declared `Content-Length` the body never reached. A controller
  had no way to tell a finished image pull, build, `logs?follow`, export or
  event stream from a truncated one, so a half-written layer or tar looked like
  the whole payload. `io.EOF` is now the only end that sends `complete`;
  anything else sends `reason: "error"` and logs the underlying read error. The
  two-value vocabulary is documented in the Drydock integration reference.
- **Non-TTY exec output is demultiplexed instead of shipped with its frame
  headers.** An `exec_start` with `tty: false` gets a stream-multiplexed
  attach from Docker, and the edge agent forwarded it byte for byte, so every
  chunk of `exec_output` began with an 8-byte `[stream type, 0, 0, 0,
  big-endian length]` header that the controller rendered as control bytes in
  the middle of the command's own output. The read loop now strips the frames
  for non-TTY sessions and merges stdout and stderr in arrival order, since
  `exec_output` carries no stream identifier; a stream that loses frame sync
  ends the session with an `exec_end` naming the desynchronization rather than
  forwarding unframeable bytes. TTY sessions are raw and are unchanged.
- **Unauthenticated callers can no longer grow the metrics registry.** The
  request counter labelled by raw HTTP method, and the 401 path counted before
  any credential check, so arbitrary method strings added label values (and
  scrape sort cost) without bound. The nine standard methods keep their label;
  anything else is counted as `method="OTHER"`.
- **Overlapping metrics scrapes share one Docker stats collection.** Each
  scrape used to start its own eight-worker stats pool, so concurrent scrapers
  multiplied Docker requests. Scrapes that arrive while a collection is in
  flight now wait for it and format the same result; the collection is
  cancelled only when the last waiter leaves.
- **A transient inspect failure no longer drops a container from the
  inventory.** A listed container whose inspect errored was removed from the
  snapshot and reported as `removed` until a later poll succeeded. It now keeps
  its last known entry and is re-inspected on the next poll. A `docker rename`
  is also picked up on the next poll instead of being masked by the inspect
  cache.
- **The Drydock log forwarder keeps partial final frames.** It used its own
  frame reader and discarded the payload of a frame cut short by the daemon;
  it now uses the shared decoder, and both adapters serve container logs
  through one code path.
- **Compose operations on the same directory serialise.** The stack lock was
  keyed by `StackName` while every file and project operation used
  `StackDir`, so two requests with different names for one directory could
  interleave. The lock now keys on the canonical stack directory.
- **Unbracketed IPv6 bind addresses work.** `BIND_ADDRESS=::1` produced
  `too many colons in address` on the API server, the edge operations
  listener and the CLI; addresses are now joined with proper bracketing, and
  the already-bracketed form still works.
- **Ed25519 admission is enforced before the body is read.** Signed requests
  buffered up to 1 MiB before taking the per-IP verification slot, so slow
  bodies bypassed the intended concurrency bound. The slot is taken first, and
  a rejected request closes the connection instead of draining the body.
- **Readiness pings are bounded.** `/_portwing/ready` ran an unbounded
  synchronous Docker ping per request; it now has a 2s timeout, one ping in
  flight shared by concurrent callers, and a 1s result cache.
- **Nonces are never accepted without being recorded.** At cache capacity a
  fresh nonce was accepted but not stored, so a captured signed request stayed
  replayable for the rest of its timestamp window. The cache now evicts
  expired entries and records, or rejects when nothing has expired.
- **Bad interval settings fail at startup instead of panicking.**
  `HEARTBEAT_INTERVAL` and `DD_POLL_INTERVAL` must be positive and within
  range, and a controller welcome carrying an out-of-range `pollInterval`
  logs a warning and keeps the configured interval rather than crashing the
  agent.

### Changed

- **`api/openapi.yaml` now matches what `/api/containers` serves.** The
  schema declared `image.tag` and `updateKind` as strings, but the wire has
  always carried the `{value, semver}` and `{kind}` objects Drydock stores
  verbatim under `DrydockCompat` 1.4.0. The schema moved to the objects and
  gained the `health`, `architecture`, `os` and `created` fields; a contract
  test now pins the served types to the file.
- **The MCP docs describe the credential honestly.** The MCP tools are
  read-only, but the credential that authenticates `/_portwing/mcp` is the
  same one that authenticates the Docker proxy, and there is no scope tier.
  The page now says so and points at per-client Ed25519 keys as the isolation
  the code provides.

## [v0.9.16] - 2026-09-07

### Changed

- **Web dependency refresh.** The website, docs and analytics packages move to
  Next.js 16.3.4, posthog-js 1.427.0, Biome 2.5.12, PostCSS 8.5.28 and the
  current `@types/node` and `@types/react-dom` pins, with `package-lock.json`
  and the analytics source test (posthog-js version and extension bundle size)
  synced to match. No Go, protocol or workflow changes.

## [v0.9.15] - 2026-09-07

### Changed

- **The competitive landscape lives only on the docs site now.** The root
  `COMPETITIVE-LANDSCAPE.md` working file is no longer in the repository;
  the published comparison at
  [portwing.codeswhat.com/docs/competitive-landscape](https://portwing.codeswhat.com/docs/competitive-landscape)
  is the one source, and README, ROADMAP and the design docs link there.
  Docs-only release, no binary or protocol change since v0.9.14.

## [v0.9.14] - 2026-09-06

### Fixed

- **A failed host-metrics collection now goes on the wire instead of being
  swallowed.** The edge agent logged the error at debug level and sent
  nothing, so on a host with no procfs the tunnel emitted zero metrics frames
  and nothing on the wire separated an unsupported host from a supported one
  that had stopped reporting. Liveness was never the gap: the agent pings on
  the same tick. The metrics tick now emits an `error` frame carrying
  `host-metrics-unavailable` and the collection error, on the same cadence as
  the `metrics` frame it stands in for. Whether that surfaces anywhere is the
  controller's call, and no controller acts on it yet: Drydock drops any
  `error` frame that carries no `requestId`, with no log and no state change,
  which is also what makes the frame safe to send unnegotiated. What changed
  is that the failing tick now carries a signal a controller can read instead
  of nothing at all. It deliberately does not send the partially populated
  snapshot collection returns alongside the error, because a zero-filled
  metrics frame reads as a real measurement of an idle host — the same reason
  the Prometheus endpoint omits the host series behind
  `portwing_host_metrics_supported 0`. The log follows the transitions
  rather than the ticks — the first failure warns, repeats while the host
  stays broken drop to debug, and a recovery says so once at info — because
  a permanent failure warning every 30 seconds buries the tick that changed.
  Documented in SPEC section 8.
- **A dropped tunnel no longer wedges a streamed request's `requestId` for 30
  seconds.** Connection teardown closed the exec sessions but left every
  `bodyStream: true` reassembly registered with its idle timer running, so a
  controller that reconnected and retried the same `requestId` was answered
  with a duplicate-`requestId` rejection until the 30-second idle timeout
  expired. Teardown now drains those pending bodies and stops their timers
  alongside the exec sessions, so the retry is accepted immediately.
- **SIGTERM now stops the edge agent promptly against a quiet controller.**
  The read pump only looked for shutdown between messages, so once it was
  parked inside a socket read a cancelled context was invisible to it until
  the controller said something or the read deadline expired — and that
  deadline floors at 60 seconds. A healthy controller with nothing to send is
  exactly that case, so a container told to stop sat there well past the 10
  seconds `docker stop` waits and the 30 Kubernetes waits before following up
  with SIGKILL. Ordinary restarts and rolling deploys ended in a killed
  process instead of a clean exit, with in-flight work dropped rather than
  finished. Shutdown now closes the controller connection as soon as the
  context is cancelled, which fails the blocked read at once and unwinds the
  agent in milliseconds. The close is not mistaken for a dropped tunnel: the
  agent still exits with the shutdown reason and schedules no reconnect on the
  way out, and a real drop still reconnects as before.

## [v0.9.13] - 2026-09-03

### Fixed

- **Docs now match the logs routes' real status-code and stream-cap
  behavior.** `security-model.mdx`'s concurrent-stream-cap row wrongly said
  the cap excluded the adapter's SSE and follow-mode logs; the transparent
  proxy gates every `/logs` request regardless of `follow`, and only the
  adapter's own non-follow reads skip the slot. `api/openapi.yaml` now
  documents the 404 and 409 Docker status mappings and the 503 the
  follow-mode stream gate returns on both logs paths.
- **GOVERNANCE.md now describes the branch model correctly.** Changes branch
  from and merge into the active dev branch; `main` only moves by promotion.
- **The built-in image's `HEALTHCHECK` path is corrected in both the standard
  compose example and getting-started.** It probes `/health`, not
  `/_portwing/health`.
- **Website copy dropped a route and fields that don't exist, and its
  hardened compose snippet is back in sync with getting-started.**
  `llms.txt` and the cli-demo no longer describe a `POST /exec/{container}`
  route — exec goes through the Engine API (create, then start with
  `Upgrade: tcp`) — or an `exec_start` audit record carrying method/path
  fields it never had. get-started's "Secure" tab snippet now matches the
  doc: loopback bind, explicit UID 65532, `DOCKER_SOCK_GID` group_add.
- **CHANGELOG's v0.9.12 entry now records the edge-example bind-guard fix.**
  `examples/kubernetes/edge.yaml` and the observability compose `edge`
  profile needing `ALLOW_UNAUTHENTICATED_REMOTE` alongside a non-loopback
  bind landed in #272 and was the only user-visible v0.9.12 fix without a
  bullet.

### Security

- **`.gitleaksignore` no longer pins a fingerprint to a working-tree line
  number.** The cli-demo private-key finding was pinned to a line that moved
  every time the file changed, so the PR Secrets check (which restores the
  ignore policy from the base ref before scanning) failed again on the next
  unrelated edit. The demo key's body is truncated with an inline
  `gitleaks:allow` marker instead, which travels with the line's content
  rather than its position; the release contract now rejects any
  `.gitleaksignore` line that isn't a commit-pinned history fingerprint.

## [v0.9.12] - 2026-09-03

### Added

- **ClusterFuzzLite now fuzzes the same ten targets against libFuzzer and
  AddressSanitizer.** The four existing tiers all run Go's native engine, and
  the two scheduled ones keep their corpus in the Actions cache, which evicts an
  entry after seven days without a hit. This one rebuilds the identical
  `func Fuzz*(f *testing.F)` targets through OSS-Fuzz's base-builder-go
  (`.clusterfuzzlite/`), runs a second mutation engine over them, and commits
  what it finds to a branch, so the corpus does not expire. 300 seconds
  across all ten on a pull request that touches Go, an hour every Saturday, and
  a corpus prune on Wednesday, which are separate workflows so a green prune
  cannot close the tracking issue a crashing batch run opened. The corpus lives
  on an orphan `clusterfuzzlite-corpus` branch of this repository, written with
  the workflow's own `GITHUB_TOKEN`, so there is no new secret and no second
  repository to keep. Only the two scheduled jobs can write; the pull-request
  lane reads the corpus and has `contents: read`, and the trigger is
  `pull_request` rather than `pull_request_target`, so a fork's token stays
  read-only. No fuzz body changed; two `internal/docker` test helpers moved into
  the fuzz files that use them, because this tier compiles a target's `_test.go`
  file on its own.
- **Edge mode agents can now accept a streamed request body via the new
  `edge-request-body-stream` capability (issue #205).** `request.body` is a
  JSON `RawMessage`, so it could never carry a binary or otherwise non-JSON
  body (a tar build context, or any payload too large for a single 16 MB
  WebSocket frame). A controller that has seen this token in the agent's
  `hello.capabilities` can now send `request.bodyStream: true` with the body
  omitted, followed by one or more `stream` chunks and a terminal
  `stream_end`, all keyed by the request's `requestId`; the agent reassembles
  them before dispatching the request to Docker, bounded three ways: 512 MB
  per request, 1 GB summed across every streamed body the agent is holding in
  memory, and 100 concurrent reassemblies. The aggregate byte budget is the
  one that bounds agent memory, since a per-request cap multiplies by however
  many requests are open, and it spans both stages: the buffers still
  reassembling and the reassembled bodies already dispatched, which keep
  their bytes until the Docker round trip ends. Charging only the reassembly
  stage would let a controller send `stream_end` on everything pending to
  drop the total to zero and immediately refill it. A reassembly doesn't
  claim a stream session slot until its `stream_end` lands. Over either
  limit, or past the 30s idle timeout between chunks, the agent answers with
  an `error` frame naming the `requestId` rather than dropping the request
  silently. Purely additive: a controller
  that never sends `bodyStream: true` is unaffected, and this does not by
  itself fix any controller that doesn't yet send it. Note: the matching
  controller-side chunker this depends on to actually close out #205 lives
  in a different repo and is not part of this change.
- **Standard mode now enforces the concurrent exec and stream session limits
  that SPEC 7.3 has always documented.** `MAX_STREAM_SESSIONS` and
  `MAX_EXEC_SESSIONS` (both default `100`, matching edge mode's fixed limits)
  bound concurrent streaming Docker proxy responses and hijacked exec/attach
  sessions respectively; a saturated agent answers with `503` instead of
  accepting an unbounded number of goroutines. Either variable can be set to a
  non-positive value to disable its bound, for a controller that legitimately
  drives more sessions than the default. `/api/events` SSE and follow-mode
  container log streaming share the stream bound too: both adapters check for a
  free slot before the stream starts, so a rejected SSE client is never
  registered with the broadcaster and a rejected log follow never reaches the
  daemon. Non-follow log reads are a single bounded response and stay ungated.
- **`portwing --help` and `portwing --version` now work at the top level.**
  Previously only the `hash-token`, `keygen`, and `version` subcommands were
  recognized; a bare `--help` or an unrecognized flag started the full agent and
  tried to connect to Docker instead of printing usage.
- **Web analytics captures UTM campaign labels and the referring domain.** The
  five `utm_*` parameters and `$referring_domain` now pass through the
  cookieless PostHog pipeline on an explicit allowlist; unrelated click-id
  parameters (`gclid`, `fbclid`, `msclkid`, ...) remain unreachable rather than
  filtered, and a `$referring_domain` that isn't a bare hostname or `$direct` is
  dropped.
- **The monthly benchmark lane now fails on a regression instead of only
  recording one.** `quality-bench-monthly.yml` compares each run against the
  `benchmark-results.txt` artifact of an earlier successful run using benchstat,
  and fails the job when `sec/op` or `B/op` regresses by more than 10% and
  benchstat calls the difference statistically significant, or when a metric
  that used to be zero starts allocating (benchstat reports that as `?` rather
  than a percentage, so a percentage-only check would miss the zero-allocation
  path that is most worth catching). The comparison table lands in the run
  summary with the regressing rows called out. The baseline is a prior artifact
  rather than a file the lane commits, so nothing writes to the repository on a
  cron; artifacts last 90 days against a monthly cadence, so a skipped month
  still leaves one in reach. GitHub-hosted runners rotate CPU models and
  benchstat will not compare across hardware, so the lane walks back through
  recent successful runs for one that matches and reports without gating when
  none does. Dispatching with `accept_new_baseline` records an intended slowdown
  as the new baseline. `allocs/op` is measured and reported but not gated: it is
  a small integer, so the smallest possible change is often more than 10% and a
  percentage threshold says nothing useful about it.
- **A local `CODE_OF_CONDUCT.md` is back at the repository root.** v0.9.7
  removed it in favour of the organisation-wide document the `.github`
  repository serves to any repo without its own. It returns as the full
  Contributor Covenant 2.1 verbatim rather than the fifteen-line summary that
  was there before, so the text a contributor reads lives in the repository
  they are contributing to. `README.md` and `CONTRIBUTING.md` link to it by
  relative path and the reporting address is unchanged at
  `security@codeswhat.com`.
- **The weekly soak and monthly mutation lanes now keep a queryable history of
  their headline numbers instead of only the most recent run's.** Both lanes
  print to the run log and step summary and nothing else, so a leak that adds
  a few MiB of RSS a week never trips the 64 MiB budget on any single run and
  is invisible in all of them; the same is true of a mutation score drifting
  down inside its floor. Each lane now ends with a separate job that appends
  that run's numbers to `quality-history`, an orphan branch in this repository
  holding one append-only JSONL file per lane: baseline/final/growth RSS with
  the request and error totals for soak, and per-package efficacy, mutator
  coverage, mutant counts and the floor they were measured against for
  mutation. Read a series with `scripts/quality-history.sh <lane> [--last N]`.
  Only `schedule` and `workflow_dispatch` runs record. `contents: write` is
  scoped to that recording job alone, which builds nothing and runs no product
  code, so the credential never sits in the job that spends four hours running
  the agent or the one that executes mutated source. An append that cannot
  reach the remote emits a warning and exits 0 rather than turning a green
  quality lane red, and a record already present is never written twice. The
  branch shares no history with `main` or any `dev/*` branch and is never
  merged, so no tracked file changes on a cron and nothing here reaches a
  released tree.

### Fixed

- **Host disk metrics use the Docker daemon's real data root and report a
  failed reading instead of a fake zero.** `host_metrics` and the Prometheus
  host series previously assumed `/var/lib/docker`; the data root is now
  resolved from the daemon's `/info` on first collection (2s timeout, retried
  at most once per 30s on failure, unaffected by `SKIP_DF_COLLECTION`). A
  `statfs` failure — wrong data root, unreadable filesystem — no longer reports
  0 bytes as though the disk were empty: the snapshot carries
  `diskMetricsAvailable: false` and a `diskError` string, and `/metrics` reports
  `portwing_host_disk_metrics_available 0` with the disk byte series omitted.
  `portwing_host_metrics_supported` continues to track only the `/proc`-backed
  fields (CPU, memory, network, uptime); disk collection runs after that pass
  and is skipped when it fails, so disk is never available while it reports 0.
- **`host_metrics` reports a missing procfs instead of a zero-filled
  snapshot.** A native macOS install (including the Homebrew cask) previously
  got back `isError:false` with `memoryTotal`, `diskTotal`, and `uptime` all
  `0` — indistinguishable from a real reading of an idle host. The MCP tool now
  returns an explicit error, and `/metrics` reports
  `portwing_host_metrics_supported 0` with the host resource series omitted
  rather than a flat zero line.
- **`GET /api/containers/{id}/logs` (both adapters) now maps Docker's 404 and
  409 through instead of collapsing both to 500.** The sibling delete handler
  already mapped these correctly; the log handlers didn't share the fix. The status is
  now carried on a typed Docker API error rather than pattern-matched out of
  the formatted error message, which a container literally named `status 404`
  could previously spoof into the wrong HTTP status.
- **Wrong-method requests to `/_portwing/mcp` and `/api/portwing/enroll` return
  405 instead of a bare Docker-proxy 404.** Both were registered as exact
  method+path patterns, which lets Go's `ServeMux` fall through to the
  Docker-proxy catch-all on any other method instead of reaching the handler's
  own 405 response.
- **The docs and marketing site footer copyright year no longer causes a hydration
  mismatch.** It was computed with `new Date().getFullYear()` at both build
  time and in the browser, which disagree for a visitor whose local clock
  crosses into January before the static export is rebuilt. The year is now
  baked into the build once and shared by server and client output.
- **UTM values can no longer smuggle a path, query string, fragment, or
  percent-escaped separator through the analytics allowlist.** The guard
  missed `?`, `#`, and `\`, and only decoded a value once, so a doubly-encoded
  separator (e.g. `%252Facme`) reached the sanitizer looking harmless while a
  downstream decode would have rebuilt the real path. A bare `%` still passes,
  so values like "50% off" are unaffected.
- **A closed edge exec session leaves the session registry before its `done`
  channel is signalled.** `ExecSession.Close` closed `done`, closed the
  connection, and drained the inbox before unregistering, so a waiter that saw
  `done` closed could still find the session registered and the session held
  one of the `maxExecSessions` slots for the length of the drain. The
  unregister now runs inside the same locked section, ahead of `close(done)`,
  so a waiter that observes `done` closed will not find the session still
  registered. This does not stop all enqueueing: `HandleInput` can no longer
  enqueue once `closed` is set, but a racing `HandleResize` may still land a
  zero-reservation item that `inputWriter` picks over `done`; that item is
  harmless because `doResize` then runs against the already-cancelled session
  context and aborts. The exec ID is released at the same point, which
  slightly widens the window in which a controller reusing that ID could see
  the old read loop's last frames.
- **The shipped edge examples start again under the non-loopback bind guard.**
  `examples/kubernetes/edge.yaml` and the `edge` profile in
  `examples/observability/docker-compose.yml` set `BIND_ADDRESS=0.0.0.0`
  alongside `DRYDOCK_URL` without `ALLOW_UNAUTHENTICATED_REMOTE`, which the
  edge operations listener's non-loopback bind guard rejects: the agent exits
  1 before serving anything. Both now set `ALLOW_UNAUTHENTICATED_REMOTE` to
  `true` next to the bind, with a comment on the trade-off, and the stale
  comments describing the old single-variable opt-in are corrected. A copy
  taken from either example before this release needs the variable added by
  hand; upgrading the agent does not repair it.

### Security

- **Adjudicated GHSA-vp52-pcj8-j9qc (CVE-2026-84304, HIGH) in the published
  container image.** The first live run of the weekly published-image rescan
  failed both gating legs of v0.9.11 on `google.golang.org/grpc` v1.83.0. The
  carrier is not portwing, which has no grpc in its module graph at all: it is
  the Wolfi-packaged `docker-compose` binary the image ships so stacks can be
  deployed. There is nothing to bump to. Compose's newest release, v5.5.0, pins
  grpc v1.83.0, Wolfi's newest package still embeds it, and the advisory's
  vulnerable range is `<= 1.83.0`, so an older Compose is no better. The
  advisory needs an unauthenticated peer fragmenting HTTP/2 DATA frames at a
  gRPC server, and the only gRPC server Compose can run is BuildKit's session
  over the hijacked Docker `/session` connection, never a network listener;
  portwing also spawns Compose as a short-lived subprocess per request, but that
  subprocess shares portwing's memory cgroup rather than one of its own, so a
  cgroup-level OOM kill could still take the whole container down. The argument
  here is unreachability, not isolation. Suppressed in `.grype.yaml` scoped to
  that binary and pinned to v1.83.0, so the ignore won't silently follow
  whatever grpc Wolfi ships next; the weekly rescan just stops matching once it
  drifts, which is why the entry carries a review-by date of 2026-11-15 and a
  contract test that fails if the scope is widened.
  Compose's `main` is already on grpc v1.83.2, so the real fix lands with the
  next Compose release.
- **Dropped the stale `.grype.yaml` OpenSSL suppression entries for
  CVE-2026-54876 and CVE-2026-14456.** Wolfi shipped `libcrypto3`/`libssl3`
  3.6.4-r0 and Alpine shipped 3.5.8-r0, both past the entries' pinned
  3.6.3-r4/3.5.7-r0 versions, and a fresh `grype` scan of the published
  0.9.11 image confirms neither CVE matches at the current versions on any
  scanned platform (amd64, arm64, armv7). The six dead entries (two CVEs
  across the Wolfi pin and, for CVE-2026-14456, the separate armv7 Alpine
  pin) are removed rather than left matching nothing.
- **`golang.org/x/crypto` bumped to v0.56.0**, clearing GO-2026-6354 and
  GO-2026-6355 (CVE-2026-78662, CVE-2026-56855), two `x/crypto/ssh` channel
  deadlock advisories. Same shape as the v0.55.0 move below: portwing imports
  only `x/crypto/argon2` and `govulncheck` reports zero called
  vulnerabilities, so this clears the scanner gate rather than a live
  exposure. The `.grype.yaml` GO-2026-5932 pins moved in lockstep.
- **`golang.org/x/crypto` bumped to v0.55.0**, clearing GO-2026-6303
  (CVE-2026-56854). The advisory is scoped to `x/crypto/ssh`; portwing imports
  only `x/crypto/argon2`, and `govulncheck` reported zero called vulnerabilities
  before and after. The `.grype.yaml` exclusions for portwing's own module and
  binary move to v0.55.0 in lockstep; the entry covering the Wolfi-packaged
  `docker-compose` binary's own embedded `x/crypto` is unaffected.

### Changed

- **Evaluated ML-DSA for the edge hello and the standard-mode request
  signature, and deferred it.** `docs/design/mldsa-edge-auth.md` records the
  decision with measured numbers: ML-DSA-87 costs 4,627 signature bytes and
  2,592 public-key bytes against Ed25519's 64 and 32, which is affordable once
  per connection on the hello and roughly +6,084 bytes on every standard-mode
  request. It sketches hybrid Ed25519 + ML-DSA-87 on the hello once Drydock
  ships a verifier that stores both public keys on one identity record, guards
  the new signature field separately from the existing one, and carries a
  per-identity flag making the post-quantum signature mandatory; that rollout is
  controller-first and is not backward compatible. It rejects a per-request
  post-quantum signature outright, and names a key rotation cadence as the
  mitigation that matches the threat today, with a documented caveat that
  zero-downtime rotation works in standard mode but not in edge mode.
- **Documented four real gaps between the API reference/OpenAPI spec and the
  handlers.** `GET /api/log/entries` and `POST /_portwing/mcp` were live,
  auth-required routes the reference omitted; the OpenAPI spec was missing the
  MCP handler's `202`/`400` responses; and the reference wrongly implied the
  MCP endpoint was available in edge mode, which never registers it.
- **The Prometheus label escaper has one implementation.** `server.go`,
  `edge/client.go`, and their tests each carried a copy of the same
  backslash/quote/newline escape; all now call the single exported
  `metrics.EscapeLabelValue`. No metric name, label, or value changes.
- **Removed dead code found with no production callers:** `docker.DemuxLogStream`
  (superseded by `DecodeContainerLogStream`) and `auth.checkFilePermissions`
  (a byte-for-byte duplicate of `openCredentialFile`'s permission check, which
  callers already use directly), along with the tests that existed solely to
  exercise them.
- **`protocol.MetricsMessage` matches `metrics.HostMetrics` again.**
  `DiskMetricsAvailable` and `DiskError` were added to `HostMetrics` without
  being mirrored on the message type that documents the host-metrics wire
  shape. The wire never regressed: `sendMetrics` and `toolHostMetrics` both
  marshal the collector's `HostMetrics` value directly and nothing in the agent
  ever constructs a `MetricsMessage`, so both fields have been going out over
  the tunnel all along. Nothing type-checked the declaration against the struct
  it documents, which is how it drifted unnoticed. A reflection-based parity
  test now fails on a JSON field or tag option present on one type and not the
  other, in either direction, backed by a wire-level round trip that pins
  `diskMetricsAvailable` as always present and `diskError` as `omitempty`.
- **Competitive claims re-verified against primary sources.** The market audit
  moved from its 2026-07-28 snapshot to 2026-08-29. Komodo Periphery is repinned
  to v2.3.2 and Arcane Agent to v2.9.0; Hawser stays at v0.2.46, still its
  latest release. The Komodo authentication claim is corrected: v2.0.0 replaced
  passkey auth outright rather than supplementing it, and Core and Periphery now
  use automatically generated public/private key pairs exchanged over a
  Noise-protocol handshake. The docs-site table regained the verifiable release
  artifacts and credential rotation rows it had dropped, and the matrix header
  now stamps the current v0.9.11 instead of v0.8.1.
- **Arcane repinned to v2.10.1, and the edge agent auth row is no longer a
  tie.** Arcane v2.10.0 moved session tokens, OIDC verification, passkeys, and
  edge mTLS to ML-DSA-87, the FIPS 204 post-quantum signature scheme, so all
  three comparison surfaces (the repo matrix, the docs-site table, and the
  `/compare/arcane` page) stamp v2.10.1 instead of v2.9.0, and the
  `/compare/arcane` "Agent authentication" verdict moves from `tie` to
  `competitor`. The claim is
  bounded on both sides. Arcane's edge mTLS is still opt-in, its agent token
  still bootstraps the first enrollment, and an existing ECDSA P-384 CA keeps
  issuing P-384 client certificates, so only a freshly generated CA is
  ML-DSA-87. Portwing's Ed25519 hello and per-request signatures are not weaker
  against any attacker that exists today, but they are classical and Portwing
  has no post-quantum option on any surface, which is the difference the row
  now records.
- **Direction parity is scoped to direction support, not robustness.** Every
  reviewed peer does support both inbound and outbound modes, so that claim
  stands, but two maintainer-confirmed gaps are now recorded alongside it:
  Hawser's edge mode still binds an HTTP listener on port 2376 across all
  interfaces unless `BIND_ADDRESS` is set, and Komodo's outbound leg ignores
  `https_proxy` and can stall reconnection on a hardcoded handshake timeout.
  Portwing's own edge listener defaults to loopback and refuses a non-loopback
  bind unless the operator sets `ALLOW_UNAUTHENTICATED_REMOTE`.
- **Corrected four authentication and TLS claims the docs stated as fact.** The
  authentication page said Drydock's bundled `AgentClient` does not implement
  Ed25519 request signing, leaving standard-mode signing available only to
  custom clients; it does, through `DD_AGENT_{name}_AUTHMODE=ed25519` with
  `SIGNINGKEYID` and `SIGNINGKEY`. Both Drydock integration pages named
  `X-Dd-Agent-Secret` and `X-Portwing-Token` as the only accepted credentials,
  omitting `Authorization: Bearer`, the five `X-Portwing-*` signature headers,
  and the rate-limited `POST /api/portwing/enroll` bootstrap exception that
  authenticates with the one-use enrollment token in its body. The edge
  connection sequence still offered a token SHA-256 hash as the fallback when
  `PRIVATE_KEY_FILE` is unset, which startup rejects outright: edge mode is
  Ed25519-only. And `security-grype.yml` justified having no testssl job with
  "Portwing does not operate a TLS listener of its own", which standard mode's
  `TLS_CERT`/`TLS_KEY` contradict.
- **Soak coverage is credited to the workflow that actually provides it.** The
  README and five docs pages attributed edge mode's multi-agent reconnect,
  exec, backpressure, and continuous-log soak to Portwing; that gate is
  Drydock's cross-repo `quality-portwing-fleet-soak.yml`. Portwing's own
  `quality-soak-weekly.yml` covers the standard/generic HTTP path and SSE
  connect/hold/disconnect churn, and it samples resident set size and nothing
  else — `scripts/soak.sh` fails when growth from the post-warmup baseline
  exceeds 64 MiB and never reads a thread or goroutine count, so both the "zero
  RSS/goroutine growth" wording and the "RSS + thread drift" job name
  overclaimed what the run measures. The job is renamed to "Soak (portwing RSS
  growth)"; the soak itself is unchanged.
- **Moved the Go toolchain to 1.27.0.** `go.mod`'s `toolchain` directive and the
  digest-pinned `golang:*-alpine` builder images in `Dockerfile`,
  `Dockerfile.armv7`, and `Dockerfile.dev` now match, as the release contract
  check requires. The CI lint script also moves to golangci-lint v2.13.2; this
  part isn't a routine version bump, since v2.12.2's vendored staticcheck
  panicked on Go 1.27's stdlib (`buildir: package "poll" ... unexpected expr:
  *ast.KeyValueExpr`) instead of reporting lint errors, and v2.13.2 is the
  first release built against a staticcheck that parses it.
- **Release archives are byte-reproducible.** GoReleaser stamps the binary with
  `mod_timestamp: {{ .CommitTimestamp }}`, and the `LICENSE*`, `README*` and
  `CHANGELOG*` entries are now named explicitly so each one's mtime pins to the
  commit date. They were auto-included with their own filesystem mtimes, which
  defeated the binary's pin and left two builds of the same tag producing
  different bytes. Archive contents are unchanged. `Dependency Review` also
  runs on pushes to the dev branch now, not only on pull requests, so a change
  that reaches the branch outside a PR is still scanned.

## [v0.9.11] - 2026-08-27

### Fixed

- **Published-image security gates remain stable across advisory aliases.**
  The reviewed Grype policy now pairs the Go vulnerability and GitHub advisory
  IDs for two Docker Engine findings embedded as module metadata in the
  third-party Docker Compose client. Every exclusion stays pinned to the exact
  module version and `/usr/bin/docker-compose` path, while source and binary
  guards fail if either affected daemon package is ever linked. Mutation tests
  reject a missing alias or any broadened package, version, type, or path scope.
  This release supersedes v0.9.10, whose published artifacts passed signing,
  provenance, install, and pull verification before its final published-image
  scan caught the identifier drift and failed the release run.

## [v0.9.10] - 2026-08-27

### Added

- **Privacy-first web analytics now records page exits and canonical paths.**
  The shared PostHog contract enables `$pageleave` so single-page reading time
  and bounce behavior are measurable, and supplies the `$pathname` field used
  by page, entry-page, and exit-page reports. Both navigation events keep the
  existing finite route allowlist and collapse unknown paths to `/_other`.

### Security

- **Release publishing now verifies provenance before granting write access.**
  The tag workflow first proves that the tagged commit is on `main` and has a
  successful `ci-verify.yml` run in a read-only job. The privileged publishing
  job depends on that result and uses the protected `Production` environment.
  The release-cut workflow also refuses to create a tag for a commit outside
  `main`.
- **Fresh installer configs are private from creation.** The installer creates
  `/etc/portwing` as root-owned mode `0700` and its generated config as
  root-owned mode `0600`, including when the directory already exists. It also
  normalizes existing config ownership and modes without replacing operator
  content.
- **Plaintext standard-mode examples bind to loopback.** Compose and `docker
  run` examples and newly generated service configs now use `127.0.0.1` and
  explain that remote access needs Portwing TLS or a private listener behind a
  TLS-terminating reverse proxy.
- **Enrollment bodies are time- and concurrency-bounded.** Unauthenticated
  enrollment JSON must arrive within 10 seconds, with at most two active
  requests per client and 32 across the agent. Enrollment audit actors now use
  the same validated trusted-proxy client resolution as rate limiting.
- **Ed25519 timestamp validation handles the full signed range.** Extreme
  future timestamps can no longer overflow duration negation and bypass the
  configured clock-skew window.
- **Edge exec input is byte-bounded and session IDs are unique.** Decoded input
  frames are capped at 64 KiB, each session retains at most 1 MiB across queued
  and in-flight writes, and empty or duplicate exec IDs are rejected before
  Docker work starts.
- **Edge outbound buffering has a connection-wide byte budget.** Queued and
  in-flight WebSocket envelopes are capped at 128 MiB, reservations follow the
  connection generation through write or discard, and legacy buffered Drydock
  log requests are limited to one at a time.

### Fixed

- **Container archive downloads stream through standard and edge modes.** GET
  archive responses, including versioned paths with query strings, no longer
  take the bounded whole-body proxy path; PUT archive uploads keep their normal
  non-streaming response handling.
- **Load tests fail closed.** The load generator exits unsuccessfully when it
  completes no requests, encounters a transport error, or receives any non-2xx
  response, so soak runs can no longer report success without exercising a
  healthy agent.
- **Compatibility contracts are enforced at their real boundaries.** CI now
  drives interactive edge exec against dockerd and requires exact hijack 502
  responses, generic log query forwarding, and ack-before-snapshot SSE order.
- **Standard-mode exec relays terminate when either side closes.** Client EOF
  half-closes Docker input so remaining output can drain, while Docker EOF or a
  fatal copy error closes both connections and unblocks the peer goroutine.
- **Compose operation locks are reclaimed.** Per-stack serialization now uses
  reference-counted entries that disappear after the final owner or waiter,
  instead of retaining every distinct stack name for the agent's lifetime.
- **Container metric scrapes use a fixed worker pool.** Large container fleets
  now create at most eight stats workers per scrape instead of one goroutine
  per container waiting behind a semaphore.
- **All authentication coverage exercises the production middleware.** The
  unused duplicate raw-credential wrapper is gone, and token, rate-limit,
  metrics, audit, streaming-interface, and benchmark paths use the combined
  credential and Ed25519 middleware.
- **Ed25519 key IDs have one implementation.** Registry loading, enrollment,
  and edge hello identity now share `KeyIDForPublicKey`, backed by a generated
  key registry round-trip regression.
- **Interactive Docker attach works through standard mode.** Exact exec-start
  and container-attach upgrades now share a bounded, credential-stripping Unix
  socket relay that preserves buffered client input and bidirectional traffic.
- **Shutdown retains final audit records.** Active HTTP and hijacked handlers
  drain before the audit sink closes, including successful retries after a
  timed-out shutdown.
- **The first container refresh is published immediately.** Standard-mode SSE
  clients connected during startup now receive the initial inventory correction
  instead of waiting for the first polling interval.
- **Container logs preserve both Docker stream formats.** Drydock REST, the
  generic API, and MCP now share one decoder for raw TTY output and multiplexed
  stdout/stderr frames, including short live output and fragmented lines.
- **Compose rejects unsupported operations before any side effect.** Invalid
  operations no longer create stack locks, replace stack files, or attempt a
  registry login. Registry authentication now accepts documented bare hosts and
  host-and-port forms while continuing to reject unsafe URI components.
- **Health-only container changes reach polling and event consumers.** Refresh
  diffs compare health details nil-safely, and Docker `health_status: ...`
  actions are forwarded without losing the reported value.

## [v0.9.9] - 2026-08-23

The output of a whole-app audit: five parallel review lanes plus an
outside-family pass over the codebase at v0.9.8, every finding adversarially
verified before it was accepted, and every accepted finding fixed. Nothing
here is a feature request; each entry below traces to a confirmed defect.

### Added

- **Non-JSON response bodies now cross the edge tunnel, when negotiated.** The
  edge response envelope's `body` is a `json.RawMessage`, so a Docker API
  response that isn't valid JSON — the plain-text `OK` from `GET /_ping` —
  could never be carried. The agent now advertises an `edge-response-body-b64`
  capability in its hello; a controller that echoes it in the welcome's new
  `capabilities` field gets every non-streaming response body as standard
  base64 in a `bodyBase64` field. Negotiated rather than versioned on purpose:
  a version bump is a terminal mismatch that breaks any disagreeing pairing,
  while an old controller's welcome simply lacks the value and the agent keeps
  the legacy encoding. Requires a Drydock with the matching decoder
  (CodesWhat/drydock#852) to take effect; without one, an unencodable body now
  produces an error envelope instead of leaving the controller waiting forever
  for a response that will never arrive.

### Security

- **Edge mode refuses a plaintext controller URL.** Edge mode never
  authenticates the controller — trust rests entirely on TLS — yet
  `DRYDOCK_URL` accepted `http://` and `ws://` verbatim, so an on-path
  attacker who won the connection race could drive dockerd. Startup now fails
  closed on a plaintext scheme unless `ALLOW_INSECURE_EDGE_URL=true`, which
  warns on use and is for trusted local testing only.
- **The edge operations listener refuses non-loopback binds.** The listener
  serving health, metrics, and the audit export has no inbound
  authentication, and `BIND_ADDRESS=0.0.0.0` silently exposed the full audit
  trail. It now refuses a non-loopback address unless
  `ALLOW_UNAUTHENTICATED_REMOTE` is set, mirroring standard mode's guard —
  same env var, same fail-closed semantics.
- **The nonce-replay window is closed.** The timestamp check accepts clock
  skew symmetrically, but the nonce TTL equalled the skew window, so a nonce
  was evicted before its signature stopped being timestamp-valid — a captured
  request replayed in that gap passed both checks. Nonce retention is now
  twice `MAX_CLOCK_SKEW_SECONDS`, the full span a signed timestamp can stay
  valid.
- **A slow-trickled body can no longer pin goroutines before
  authentication.** The Ed25519 auth path read the whole request body with no
  deadline (`ReadTimeout` is deliberately 0 for streaming), so unauthenticated
  slow-drip connections each held a goroutine indefinitely. The auth body read
  now carries a 10-second `ResponseController` deadline, cleared before the
  streaming handlers so their unbounded reads are untouched.
- **Edge response-encoding failures sanitize wire-derived log fields.** Remote
  request IDs and paths pass through the same log sanitizer as other
  tunnel-controlled values before an encoding failure is recorded.

### Fixed

- **Shutdown waits for in-flight handlers to drain.** On SIGTERM the process
  exited the instant the listener closed, cutting an in-progress compose
  deploy or image pull mid-flight and leaving it partially applied. `run()`
  now waits for `Shutdown` to return — handlers drain or the shutdown timeout
  elapses — before `os.Exit` is reached.
- **Compose operations are serialized per stack.** Two concurrent `up`
  requests for the same stack could interleave file writes, deploying one
  caller's configuration while reporting success to the other. A per-stack
  lock is held from file write through `docker compose`, so same-stack
  requests serialize while different stacks stay concurrent.
- **The exec handshake is bounded.** `StartExec` dialed the Docker socket and
  blocked on the 101 upgrade with no deadline; a daemon that accepted the
  connection but never answered hung the goroutine forever, and each wedged
  session counted against the 100-session exec cap until restart exhausted
  it. The dial now honors the request context and the handshake carries a
  connection deadline.
- **Compose output is capped and the logs tail clamped.** `Execute` buffered
  a subprocess's entire stdout+stderr unbounded, and a `logs` call without a
  positive `tail` dumped the full container log — either could OOM the agent
  managing every other stack. Combined output is now capped at 10 MB with a
  truncation marker, and `logs` always passes `--tail` (default 100, max 500).
- **One shared Docker event stream.** `EventBroadcaster`'s registry was dead
  code while every SSE client opened its own `/events` connection to dockerd
  with its own reconnect loop. One upstream subscription now fans out to all
  clients, started on first register and cancelled on last leave.
- **Finished edge log streams release their context registration.** Every log
  stream that ended normally leaked its child registration on the
  connection-lifetime context — unbounded growth on a tunnel designed to stay
  up for weeks. Stream cleanup now cancels the context it created.
- **Edge compose requests reach the ComposeManager.** Edge mode advertised
  the `compose` capability but forwarded `/_portwing/compose` to dockerd,
  which 404s — a stack deployed through the tunnel never deployed. The path
  is now routed to the ComposeManager, mirroring standard mode.
- **Large image and container exports stream.** `GET /images/{name}/get`,
  `GET /images/get`, and `GET /containers/{id}/export` fell through to the
  full-buffer branch — up to 100 MB of binary tar held in memory per request.
  They now take the streaming path.
- **The comparison pages take their version from `SITE_CONFIG`.** Four of the
  website's six `/compare` pages hardcoded "Portwing v0.9.2" in SEO metadata,
  JSON-LD, and hero copy, six patch releases stale. They now interpolate the
  shared version constant, so the string can't drift again.
- **Tests that accepted any outcome now assert.** Seven tests looked like
  coverage of security-critical paths but constrained nothing — `t.Logf`
  where `t.Errorf` belonged, `if x != nil` wrappers with no else, a De Morgan
  inversion that always passed, a proxy test that passed when the request
  never arrived. Each now asserts the exact contract, verified by
  hand-reverting the production behavior it guards.
- **The docs match the code.** A docs-site audit closed the gaps the release
  cycle opened: `ALLOW_INSECURE_EDGE_URL` in the env-var references, the
  capability negotiation in the wire-protocol pages and SPEC, the compose
  caps, the precise nonce-retention semantics, the auth read deadline in the
  resource-caps table, and the `enrollment` audit event in the README.

## [v0.9.8] - 2026-08-21

### Fixed

- **A test that raced its own script and failed a required gate.**
  `TestExecute_MergesStdoutAndStderr` writes a shell script and then execs it,
  while marked `t.Parallel()`. Any concurrent fork in the process inherits the
  still-open write descriptor, and exec of a file held open for writing returns
  `ETXTBSY` — `fork/exec .../compose-both.sh: text file busy`, which is what CI
  reported. Dropping `t.Parallel()` closes it deterministically, because Go
  resumes parallel tests only once the serial ones finish, so nothing else in
  the package can fork while this test writes and execs. The four other tests
  here that write a fake binary were already serial for their own reasons,
  which is why this was the only one exposed. Not a retry and not a skip.

- **The four open CodeQL alerts that extending the scan to JavaScript
  surfaced.** Adding JS/TS coverage found them on 2026-08-20 and nothing acted
  on them, which is the half of adding a scanner that actually matters. All
  four were in build and test tooling; none were in the shipped agent.

  The first attempt at all four moved them instead of fixing them. CodeQL closed
  two and opened two fresh ones on the shifted lines, and the other two never
  closed at all. An edit that keeps a rule quiet is not the same as one that
  removes the defect, and only re-running the scan tells the two apart.

  The one worth reading is `js/bad-tag-filter` in the website's CSP generator.
  It collected inline-script hashes with a pattern that recognised only
  `<script>...</script>` in lower case with an exact end tag. A browser also
  accepts `<SCRIPT>`, `</script >` and `</script foo="bar">`, and every form the
  scan missed got no hash, so the emitted CSP would block a script the page
  needs: silent at build time and fatal in the browser. The end tag now mirrors
  the start tag and the whole pattern is case-insensitive. Verified by behaviour
  rather than by the alert clearing, with a test that hashes five tag forms and
  that fails on each of the two earlier patterns.

  Two `js/file-system-race` findings were a path check followed by a read of the
  same path, in the page-weight gate and a CI config test. Both now open the
  file once and take size, mode and contents from that one descriptor, so the
  two lookups cannot land on different files. Measured before and after: the
  page-weight totals are byte-identical.

  The fourth was a test asserting that the CSP does not name Go Report Card.
  Naming one host in a deny check only catches the host you thought of, and
  writing that check as a substring or an unanchored regex is itself the bypass
  pattern the scanner flags. It now asserts the CSP's entire external origin
  list, which is the stronger claim and leaves the rule nothing to match.

- **The star-chart refresh now fires on the `v*` tag push, which is the only
  trigger that actually works.** v0.9.7 shipped it as an explicit dispatch from
  `release.yml`, and that failed on the first real release with
  `HTTP 403: Resource not accessible by personal access token`: `RELEASE_PAT`
  carries Contents RW, and creating a workflow dispatch needs Actions write.

  The two earlier attempts failed for different reasons, which is worth keeping
  apart because only one of them can be fixed by granting something. A
  `release: [published]` trigger is inert because GoReleaser publishes with
  `GITHUB_TOKEN` and GitHub creates no workflow run for an event emitted with
  that credential. The 403 is not that: creating a workflow dispatch is an
  Actions API write, and `contents: write` does not imply `actions: write`.
  `GITHUB_TOKEN` would have hit the same wall, because `workflow_dispatch` is
  exempt from the suppression rule, as is `repository_dispatch`. That exemption
  is not the same as "only those two ever run": a `GITHUB_TOKEN` `pull_request`
  also creates a run, just an approval-gated one. The dispatch pair is what
  fires unattended.

  The tag push needed nothing new: `release-cut.yml` already pushes the `v*`
  tag with `RELEASE_PAT` so that downstream workflows fire, which is how
  `release.yml` has always been triggered. The `starchart-refresh` job is
  removed from `release.yml` and the contract now asserts the working trigger is
  present as well as the broken one being absent.

### Changed

- **Both reusable-workflow callers re-pinned to `11004e4`.** The organisation's
  `starchart-refresh.yml` and `main-is-released.yml` moved together. Verified
  before adopting: the `on:` and inputs surface of both is byte-identical to the
  previous pin, so nothing in either caller changes but the SHA. The upstream
  changes tighten `main-is-released` so that a tag named `snapshot` no longer
  satisfies the invariant, and stop a promotion merge reporting drift for the
  seconds between the merge and the tag push.

## [v0.9.7] - 2026-08-21

### Added

- **A daily monitor asserts that `main` points at a release tag.** It calls the
  organisation's reusable `main-is-released` workflow, which fails when `main`
  is not exactly a tagged release, and reports how many commits past the newest
  reachable tag it has drifted. The invariant is that `main` is the version
  users actually run, so an untagged `main` head is itself the alarm: every
  scanner that describes this project, Scorecard and CodeQL and Dependabot and
  the README badges, reads the default branch and nothing else.

  It is deliberately **not** a required status check. A promotion PR's merge
  result is untagged by definition, so requiring it would make every promotion
  fail a check it cannot pass and deadlock the merge. It is a monitor, not a
  gate.

  It fails today, and that is the point rather than a defect in the monitor:
  `main` currently sits past `v0.9.6`. Clearing it is either a release cut or
  moving the unshipped work back to a dev branch, and both are decisions about
  what users see rather than something to quietly resolve.

### Removed

- **The local `CODE_OF_CONDUCT.md`, in favour of the organisation-wide one.**
  The `.github` repository serves a Code of Conduct to every repository that
  does not carry its own, so a local copy opts this repository out of that
  permanently and nobody remembers to edit two files. Both documents named the
  same reporting address, `security@codeswhat.com`, so nothing about where a
  report goes changes; the organisation-wide document is the full Contributor
  Covenant 2.1 with the enforcement ladder, where the local copy was a
  fifteen-line summary. The README and `GOVERNANCE.md` now link to it directly
  rather than by relative path, which would have 404'd once the file was gone.

### Changed

- **The star-history chart refresh is dispatched from `release.yml` instead of
  being triggered by the release event.** GitHub suppresses workflow runs for
  events emitted by `GITHUB_TOKEN`, and GoReleaser publishes the release with
  exactly that credential, so a `release: [published]` trigger on the chart
  workflow fires and starts nothing. The workflow would have read as correctly
  wired while silently never running, and the only symptom would have been a
  chart that quietly stopped updating, which is the failure a committed
  artifact was chosen to avoid in the first place. This repository already
  documented the same hazard for tag pushes in `release-cut.yml`, which is why
  the `v*` tag is pushed with `RELEASE_PAT`.

  The refresh is now a `starchart-refresh` job in `release.yml`, gated on the
  release job, dispatching the chart workflow with `RELEASE_PAT`. It needs no
  new credential and fails in its own job rather than after the release has
  already published. The release contract asserts both halves: that the
  dispatch exists, and that the chart workflow has no `release:` trigger.

- **The star-history chart ships as a light/dark pair, chosen by the README.**
  The renderer upstream now draws the chart to the house shape and emits both
  `docs/assets/star-history.svg` and `docs/assets/star-history-dark.svg` from
  one fetch, and the README selects between them with a `<picture>` element.
  A single self-theming SVG could not do this: a media query inside an SVG
  loaded through `<img>` resolves against the reader's OS preference, not
  GitHub's own theme toggle, so anyone reading GitHub in dark mode on a light
  OS got a white card. `<picture>` follows the toggle. The `<img>` stays as the
  fallback so raw file views and mirrors still render.

  The refresh workflow is re-pinned to the paired renderer and now passes this
  repository's accent colour, which upstream requires with no default so a
  caller cannot silently inherit another repository's brand. Its trigger moves
  from a weekly cron to a published release: a committed artifact refreshed on a
  schedule mutates underneath a tag that already points at it. Because
  `release: [published]` fires after the tag exists and the refresh commits to
  the dev branch, each chart ships with the following release, which is a
  one-release lag rather than a chart that is current as of its own tag.

  The release contract grew checks for all of it, each one verified by mutation
  rather than by reading it back. Two gaps turned up that way: a `<source>`
  outside its `<picture>` is inert markup that satisfied every other check
  while silently serving the light chart to everyone, and an external URL
  inside a CSS `url()` is not preceded by `=`, so it slipped the
  third-party-reference pattern entirely.

- **`Release Contract` is declared as a required check on `main`.**
  `scripts/apply-branch-protection.sh` now lists it alongside the other
  twelve. The job has been running and passing on `main` since the change
  below landed, so the context exists before anything requires it —
  declaring a context that never posts would block every PR on a check
  that can never go green. Applying it is still the one human-run step;
  the script is the declared state, not the live state.

- **The package release contract runs on every push and PR, not only when a
  tag is cut.** `scripts/package-release-config-test.sh` is what keeps the
  README, docs site, website, installation examples, Dockerfiles, and
  GoReleaser config agreeing with each other and with CHANGELOG's newest
  release. It was wired into `release-cut.yml` only, so a change that broke
  it stayed green from the PR that introduced it right up until someone
  tried to ship — and the person who then had to fix it was whoever was
  mid-release, not whoever wrote it. It now also runs as a `Release
  Contract` CI job and as a lefthook pre-push step. `release-cut.yml`
  keeps its copy: that's the gate that actually blocks a bad tag.

  The CI job carries no `if:` condition on purpose. A required context that
  evaluates to skipped reports SKIPPED rather than success, and on a
  promotion PR the push run and the PR run race to land last, which has
  already blocked a merge in this repo once.

- **The star-history chart is a committed SVG instead of a third-party
  embed.** The README pulled a live chart from `warpchart.dev` on every
  page view, which sent visitor IPs to a third party and made the section
  depend on someone else's uptime. It's now generated from GitHub's own
  stargazer timestamps and committed at `docs/assets/star-history.svg`,
  referenced by relative path, so rendering it costs no external request.
  No credential is needed: the Actions `GITHUB_TOKEN` already reads a
  public repo's stargazers, and a committed artifact needs nothing at
  runtime. `starchart.yml` refreshes it weekly through the org's reusable
  workflow, committing back only when the chart actually changed. The
  generator's output is deterministic, verified byte-for-byte across two
  runs, so a quiet week is a clean no-op rather than a churn commit.

  This is the second replacement for the same section, which is why
  `scripts/package-release-config-test.sh` now rejects **both**
  `star-history.com` and `warpchart.dev` by name in the README. Each was
  the prescribed answer at some point, and both fail the same quiet way: a
  live route serves a plausible card at HTTP 200 whether or not it has
  data, so nothing goes visibly red. A committed file fails loudly instead
  — stale is readable, missing is a broken image.

  Rejecting the two hosts turned out not to be enough on its own. Both
  rejects were case-sensitive, so `WARPCHART.DEV` made the identical
  request and passed, and the paired `require_file` only proved some file
  sat at the path — the suite stayed green with the chart deleted from the
  README, repointed elsewhere, or truncated to zero bytes. The contract now
  matches hostnames in any case, pins the `img` src to the committed path,
  and requires the SVG to carry this repo's title and a closing tag, which
  is what catches a scheduled refresh that dies mid-write.

- **CodeRabbit reviews PRs into the dev branch again.** `.coderabbit.yaml`
  set no `reviews.auto_review.base_branches`, which makes CodeRabbit
  auto-review only PRs targeting the default branch. Under the strict
  release flow every feature PR targets the active dev branch and only the
  promotion PR targets `main`, so each PR posted "Review skipped: reviews
  are disabled for this base branch" and the code was reviewed once, in
  aggregate, after it had already landed. drydock's config has carried the
  setting all along; this brings portwing to the same shape. The values are
  regexes rather than globs, so `dev/.*` covers nested dev branches the way
  `dev/**` does in the workflow triggers.

- **The Greptile second-opinion caller can fire on its own now.**
  `.github/workflows/greptile.yml` triggers on the `second-opinion` label,
  but `.coderabbit.yaml` had no `labeling_instructions` entry for it, so
  the label only ever got applied by hand and the caller never fired
  unprompted. Adding the instructions alone would have been inert:
  `auto_apply_labels` was `false`, which makes CodeRabbit evaluate the rule
  and discard the result. `suggested_labels` is on too, because auto-apply
  applies *suggested* labels — leaving suggestions off silently disables it
  and reproduces the same dead config one layer down. That's the
  combination sockguard and careerrat were verified on; drydock's
  `false`/`true` pair is the dead one.

- **README picked up the social-proof badge row and moved Documentation
  up.** `readme-shape.md` specifies a three-row badge wall; the repo had
  identity and quality/security but no third row. Release downloads, the
  GHCR image, and Sponsor fill it — no Awesome-list or localization badge,
  because this repo is in neither, and no discussions badge, because it
  renders "0 total". Documentation moves to the second slot with the
  ordering the shape gives, and gains rows for the two live site surfaces.

- **The skipped Node lint and build checks report real names.** The
  `node-ci` call left `lint-check-name` and `build-check-name` unset, and
  GitHub does not evaluate an expression in a job's name when that job
  skips, so the two reported as the literal `Node CI /
  inputs.lint-check-name` and `Node CI / inputs.build-check-name`.
  `run-lint` and `run-build` stay off: `Node CI / Web Contract` already
  runs `npm run check:web`, which covers both, and enabling them would
  gate the same property twice. Neither name is a required context. The
  two org reusable-workflow pins also gained the trailing version comment
  every other `uses:` in the repo carries.

- **CI job names converged off emoji.** All 57 emoji occurrences across the
  12 workflow files are gone, per the house no-emoji-in-CI standard:
  workflow names, job names, `run-name:` expressions, and one step's
  summary output. Renaming a job renames its check-run context, so three
  required contexts change with it (`🔑 Security: Secrets`,
  `📦 Dependency Review`, `🔍 CodeQL Analysis` lose their prefixes). The
  seven `Go CI / ...` contexts are untouched: that prefix comes from the
  caller job's own name, already emoji-free since #101, and five of the
  seven suffixes are defined in the upstream reusable workflow and are not
  this repo's to rename. `scripts/package-release-config-test.sh` now
  rejects reintroduction of the retired emoji names and fails on any emoji
  anywhere under `.github/workflows/`, so this stays converged instead of
  drifting back.

### Security

- **Nothing scanned the image users actually pull.** `security-grype.yml`'s
  container scan builds its own image from the root `Dockerfile` — a
  Wolfi-only from-source build, resolved to the runner's single
  architecture — so the multi-arch manifest `release.yml` pushes to GHCR
  went out unscanned. A new `grype-published-image` job scans the pushed
  manifest by digest, once per published platform. It uses
  `grype registry:...@sha256:...` with an explicit `--platform` rather than
  `anchore/scan-action`, which exposes no platform input and silently
  resolves only the runner's native arch out of a multi-arch manifest,
  leaving the other legs unscanned while reporting green. The digest
  resolution fails closed rather than falling back to the mutable tag, and
  the job is deliberately **not** gated on repository visibility — only its
  SARIF upload is, so the gate keeps working if the repo ever goes private.
  Against the real v0.9.6 manifest this found 2 HIGH on amd64/arm64 and 59
  findings including 1 CRITICAL on armv7, none of which any existing scan
  could see. Portwing's own binary carries zero findings on all three
  platforms.

- **`linux/arm/v7` is scanned report-only, and that is a recorded
  exception.** Wolfi publishes no armv7 repo, so `Dockerfile.release`
  builds that leg from `alpine:3.24` with Alpine's prebuilt `docker-cli`
  and `docker-cli-compose` in place of Wolfi's `docker-compose`. Those are
  compiled with Go 1.26.3 and carry ~29 Critical/High stdlib advisories,
  every one of them fixed in Go 1.26.6 — which portwing's own `go.mod`
  already pins. No Alpine branch ships a `go >= 1.26.6`-built docker
  package yet (edge is on 1.26.5, one patch short), and `musl` carries
  CVE-2026-40200 with no fix anywhere. Suppressing all of that to force the
  leg green would hide real, fixable CVEs behind entries nobody would
  revisit, so the gap is left visible instead: amd64 and arm64 fail the
  release on HIGH and above, armv7 uploads SARIF without failing.
  RELEASING.md names the upstream blocker and the flip condition, and
  `scripts/package-release-config-test.sh` asserts all three platforms and
  their exact gate values, so the leg cannot be quietly dropped or
  un-gated. An unknown `gate:` value fails the job rather than defaulting
  to report-only.

- **The release pipeline no longer pipes an unverified script to a shell.**
  The published-image scan installed Grype with
  `curl https://get.anchore.io/grype | sh -s -- -v ...`. That `-v` verifies
  the release archive, but the script carrying it is fetched over a mutable
  URL and executes before any of that verification runs, so the check sits
  inside code an attacker would already control. Replaced with a fetch of
  the pinned release assets, a `cosign verify-blob` against Grype's release
  signer, and a checksum check, all ahead of anything executing. The signer
  identity is exact rather than a regexp — read off v0.110.0's own
  certificate SAN and confirmed to reject a near-miss identity — and
  `get.anchore.io` came out of the job's egress allow-list along with the
  pipe, and `rekor.sigstore.dev` went in: `cosign verify-blob` against a
  detached certificate and signature looks the entry up in the transparency
  log before reporting success, so without that endpoint the whole release
  would have died under `egress-policy: block`. The sibling jobs in the same
  workflow already allowed it; this one was the odd one out. The binary is
  installed with `sudo` because `/usr/local/bin` is root-owned on
  GitHub-hosted runners. The job also logs in to GHCR now: the image is
  public today, so the anonymous path works, but a private repo means a
  private package, and the job exists precisely to keep scanning in that
  case.

- **CVE-2026-14456 suppressed across all three legs.** The OpenSSL QUIC
  *server* DoS matches `libcrypto3`/`libssl3` on every published platform.
  Nothing in the image is a QUIC server: `objdump -p` on the extracted
  per-platform binaries shows `docker`, `docker-compose`, and `busybox`
  link only libc, making `wget` the sole libssl consumer, and the shipped
  `wget` has no QUIC support at all. Its only invocation is the
  `HEALTHCHECK` against portwing's own loopback listener. Grype reports fix
  state "unknown" on both bases, so there is nothing to bump to. Four
  entries, version-scoped per base (Wolfi 3.6.3-r4, Alpine 3.5.7-r0) so
  either distro shipping a fix forces re-review. Review by 2026-09-15
  alongside the CVE-2026-54876 entries.

- **CodeQL now scans JavaScript and TypeScript.** The job analyzed only
  `actions` and `go`, leaving 89 tracked `.ts`/`.tsx`/`.mjs` files across
  `website/`, `docs/`, `analytics/`, and `scripts/` with no SAST coverage
  at all. `javascript-typescript` joins the existing job's `languages:`
  rather than arriving as a matrix leg or a second job: a matrix appends
  the leg value to the check-run name even when it has a single entry, so
  it would post `CodeQL Analysis (go)` and never the bare `CodeQL
  Analysis` the ruleset requires, blocking every PR on a status that can
  no longer arrive. Job name, trigger, and category are unchanged, so the
  required context is untouched. A new
  `.github/codeql/codeql-config.yml` excludes generated directories and
  deliberately sets no `paths:` allowlist, so `analytics/src` and the root
  `scripts/*.mjs` are covered too.

- **The gosec required check actually gates now.** `Security: Gosec SAST`
  was a required context running with `-no-fail` and no other pass/fail
  logic, so it could never report failure — the ruleset claimed a gate
  that did not exist. gosec has no severity cutoff of its own, so simply
  dropping `-no-fail` would also gate on LOW-severity heuristics; `G104`
  (unhandled errors) alone was 15 of this repo's 40 historical findings.
  `-no-fail` therefore stays, paired with an explicit gate on SARIF
  `level == "error"`, which is where gosec maps its own MEDIUM and HIGH
  (`getSarifLevel` in `report/sarif/formatter.go`); LOW maps to
  `"warning"` and stays advisory. The gate is ordered after the SARIF
  upload so findings still reach the Security tab on a failing run, and
  fails closed on a missing, empty, or unparseable SARIF rather than
  passing silently. No PRs are wedged by this: gosec currently reports
  zero findings, confirmed against the last five code-scanning uploads,
  the full alert history, and a local run of the pinned v2.28.0.

- **gosec and Grype dependency scanning now gate pull requests.**
  `Security: Gosec SAST` and `Security: Grype Dependency Scan (Go + npm)`
  become required contexts on `main`, taking the ruleset from 10 required
  checks to 12. This required removing the `paths:` filter from
  `security-grype.yml`'s `pull_request` trigger: a path-filtered workflow
  produces no check run at all on a PR it does not match, so requiring one
  of its jobs would leave every docs-only PR waiting forever on a status
  that never arrives. The container scan stays excluded on purpose since
  it carries `if: github.event_name != 'pull_request'` and always skips on
  PRs, and `Security: Govulncheck` stays excluded as a duplicate of the
  already-required `Go CI / Govulncheck`. The trigger's branch filter also
  moves from `dev/*` to `dev/**` to match `ci-verify.yml`, so a nested dev
  branch cannot run one gate without the other.

- **Lighthouse budgets re-recorded against the current sites.** The old
  baselines described pages carrying ~1 MB of oversized images and the
  ceilings were loose enough to hide it. The docs site sat under its limit
  the entire time it was a megabyte overweight, so it never went red.
  Marketing ceiling 2,180,000 to 1,656,000 and docs 2,630,000 to
  1,545,000, each keeping the ~7% margin over baseline the budgets always
  used. Each recorded value is now the worst case across both environments
  the gate runs in, which is what let the old numbers drift: marketing
  total byte weight measures ~144 KB higher on a local checkout than on a
  GitHub runner, and both performance scores measure lower on the runner.
  The old baseline recorded only the runner, so the local pre-push hook
  was failing on a budget CI reported as green. `performanceMin` rises to
  0.66 (marketing) and 0.65 (docs), tracking the recorded baseline within
  0.05 and carrying more headroom than the previous 0.67/0.64 pair.

### Fixed

- **Both sites were shipping logos an order of magnitude larger than they
  render.** `portwing.png` was 1102x1102 (616 KB) against a 200px maximum
  render, and `codeswhat-logo.png` was 830x835 (364 KB) against a 26px
  footer coin; each was tracked twice, once per site. This matters here
  in a way it wouldn't elsewhere: `next.config` sets `output: "export"`
  with `images: { unoptimized: true }`, so `next/image` never resizes and
  the source file size IS the delivered size. Downscaled to 400px and
  128px. Lighthouse median total byte weight: marketing 1,927,134 to
  1,548,014, docs to 1,444,340 against a 2,466,239 baseline — the docs
  site had been carrying the same ~980 KB while sitting just under its
  own ceiling. The `baseline` figures in `lighthouse/*.cjs` were left
  describing the heavier pages and are re-recorded above.

- **Marketing site was 1.9 MB over its own page-weight budget.** The
  ecosystem section's `sockguard-logo.png` and `drydock-logo.png` shipped
  at 1023x1023 (1.5 MB) and 1041x694 (472 KB) while rendering at 128x128.
  Both are now 256px, matching the `sockguard-logo-dark.png` variant
  already sitting beside them in the same component. Lighthouse median
  total byte weight drops from 2,556,783 to 1,927,134 against a 2,180,000
  ceiling — back under the 2,039,127 baseline, not just under the limit.
  The overage was failing the `web` lefthook pre-push lane, so it blocked
  every local push regardless of what the change touched.

- **Native package attestation verification was blocked by its own egress
  policy.** The `Verify Native Packages` job's harden-runner allow-list
  was missing `tmaproduction.blob.core.windows.net`, the Azure blob host
  `gh attestation verify` fetches provenance bundles from, so the step
  failed with a connection refused on the v0.9.6 cut. The sibling
  `Verify Published` job already allowed that host; the two lists now
  agree. The published artifacts were never affected — v0.9.6's packages
  verify cleanly against the same attestation off-runner.
- **Checked-in branch protection no longer under-declares the required
  checks.** `scripts/apply-branch-protection.sh` still listed the six
  original required contexts while the live ruleset had grown to ten.
  Because the script updates the ruleset in place, running it would have
  silently dropped `Go CI / Qlty Check`, `Security: Secrets`,
  `Dependency Review`, and `CodeQL Analysis` — a script named "apply
  branch protection" that weakened it. The list now mirrors the live
  ruleset, and the header documents that a stale list removes checks.

### Removed

- **Retired the duplicate govulncheck job from `security-grype.yml`.** It
  gated nothing that `Go CI / Govulncheck` did not already gate as a
  required context, and it pinned its own copy of the tool. Removing it
  would have quietly dropped the only pull-request run of
  `scripts/verify-scanner-exclusions.sh`, because the other caller lives
  in the container-scan job, which always skips on PRs. The source-level
  check therefore moved into `grype-deps`, which does run on PRs, with a
  `setup-go` step and the two extra egress hosts that needs.
  `scripts/package-release-config-test.sh` now asserts the check lives
  specifically in `grype-deps`, not merely somewhere in the file.

- **Dropped `check.trivy.dev` from the qlty job's egress allow-list.** The
  trivy plugin was retired in favour of Grype and `.qlty/qlty.toml`
  enables no trivy plugin, so the entry was a leftover hole in an
  otherwise tight block-mode list.

- **Retired the dead star-history.com chart from the README.** The embed
  had been returning an SVG that renders "GitHub restricted access to
  star data" — HTTP 200, so nothing flagged it — and it sat directly
  above the working Warpchart block, which stays. Confirmed dead rather
  than assumed: the endpoint returns byte-identical 60,125-byte responses
  for different repositories, so it serves one generic error card to
  everyone. The website copy of this embed was removed separately in
  #160, where it was also leaking visitor IPs to a third party.

## [v0.9.6] - 2026-08-19

### Added

- **Label-gated Greptile second-opinion review.** A new `Greptile second
  opinion` workflow calls the organization's reusable
  `greptile-summon.yml` whenever a PR is labeled `second-opinion`,
  passing the PR number and head SHA. `greptile.json` keeps Greptile
  pinned to `skipReview: AUTOMATIC` so it never reviews on its own —
  this is purely an on-demand tiebreaker alongside CodeRabbit's
  automatic review.
- **Go coverage now uploads to Codecov via OIDC.** A new `📊 Coverage:
  Codecov Upload` job in `ci-verify.yml` downloads the `coverage.out`
  produced by the `Build & Test` lane and uploads it tokenlessly, per the
  org's Codecov-as-coverage-cloud standard. Non-gating (`fail_ci_if_error:
  false`, `continue-on-error: true`) — the vendor-free coverage floor in
  `scripts/ci/go-test.sh` remains the real gate. Replaces the Codecov
  wiring removed in #35 when this repo briefly moved coverage to Qlty
  Cloud.

### Fixed

- **README badges point at the default branch again.** The CI and Codecov
  badges were repointed at `dev/v0.9` during PR #151 review; the CI badge
  now tracks `?branch=main` like the other workflow badges, and the Codecov
  badge drops the branch qualifier entirely so it renders correctly once the
  branch is retired.
- **Codecov upload was blocked by the egress policy.** The `📊 Coverage:
  Codecov Upload` job's harden-runner allow-list was missing
  `ingest.codecov.io`, the host the Codecov CLI actually uploads to;
  `continue-on-error` masked the failure so the job reported green while
  zero uploads reached Codecov.
- **Dropped the third-party star-history.com embed from the marketing
  site.** Every visitor's browser made a direct request to
  api.star-history.com, leaking their IP to a third party and
  contradicting the cookieless-analytics posture. The chart is removed
  rather than replaced; star-history.com had also broken upstream after
  GitHub restricted stargazer API access.

### Security

- **Dedicated gitleaks secrets gate in CI.** A new `🔑 Security: Secrets`
  job scans the full Git history and the tracked working tree with a
  SHA-pinned gitleaks binary on every push and PR, independent of the
  qlty trufflehog plugin. The four historical findings it surfaces are
  documented placeholders (docs examples and the marketing site's
  fabricated demo key), ignored by fingerprint.
- **Secrets gate now resists self-tampering on PRs.** A PR could previously
  edit `scripts/scan-secrets.sh`, `.gitleaks.toml`, or `.gitleaksignore` in
  the same change that introduces a secret, blinding the scan of its own
  diff. On `pull_request` events the `🔑 Security: Secrets` job now restores
  those three files from the base ref before scanning, so a PR under test
  can't alter the gate that checks it; legitimate scanner/policy changes
  take effect after merge. Closes the self-tamper window CodeRabbit flagged
  on #144.
- **Scheduled ZAP baseline scan for the public sites.** A new weekly
  `🕷️ Security: ZAP Baseline` workflow runs a passive-only OWASP ZAP
  baseline scan against portwing.codeswhat.com — the appropriate DAST
  tier for a static, no-auth, no-cookie marketing/docs export, not a PR
  gate. `.zap/rules.tsv` documents and ignores ten dry-run findings
  (cache-control advisories, the deliberate `style-src unsafe-inline`,
  fabricated demo/example data flagged as private-IP disclosure, and
  same-origin SRI/COEP advisories that don't apply to this site), each
  with an evidence-backed justification.
- **ZAP baseline scan now fails closed on untriaged findings.** Dropped
  `cmd_options: '-I'` from `security-zap-baseline.yml`. With `-I` set,
  any finding not already in `.zap/rules.tsv` defaulted to `WARN`, and
  `-I` suppressed `WARN` from failing the job — so a brand-new finding
  would report green every week instead of failing for a human to
  triage and either fix or add to the rules file with a justification,
  the way the existing ten entries were handled. The ten already-vetted
  rules stay `IGNORE` and don't fail; only unlisted/new findings do.
- **Supply-chain claims qualified as SLSA Build L2.** README.md and
  SECURITY.md now say "SLSA Build L2 provenance" instead of the
  unqualified "SLSA provenance," matching what the release pipeline
  actually attests.
- **Native package release verification now checks build-provenance
  attestation.** `release.yml`'s `verify-native-packages` job runs
  `gh attestation verify` against every downloaded `.deb`/`.rpm`
  alongside the existing cosign signature check, closing the loop on the
  SLSA Build L2 attestation the pipeline already produces via
  `actions/attest-build-provenance` (`subject-checksums:
  dist/checksums.txt`) for every GoReleaser binary, native package, and
  per-archive SBOM. SECURITY.md's scope section now documents that
  coverage explicitly, matching what RELEASING.md already described.
- **Documented the signed-release-tags decision.** RELEASING.md now
  explains why `release-cut.yml`'s pushed tag stays a plain annotated
  tag rather than GPG/SSH-signed: GitHub can't verify an Actions-minted
  tag signature without real key management, and the Cosign artifact
  chain identity-pinned to `release.yml` is already the signature of
  record. Matches the house decision landed in CodesWhat/drydock#759. A
  `refs/tags/v*` protection ruleset (deletion/update/non-fast-forward,
  no `required_signatures`) lands separately as an org-side settings
  change.

### Removed

- **Deprecated trivy qlty plugin.** Trivy is deprecated org-wide in favor
  of Grype (already the vuln-scanning tool in CI); the `trivy` plugin
  block and every `trivy:*` triage entry are gone from `.qlty/qlty.toml`.
  The DS*/KSV* misconfig rules it triaged were already flagged and
  triaged in parallel by checkov's `CKV_DOCKER_*`/`CKV_K8S_*` rules
  (checkov was already enabled and covers the same Dockerfile and
  Kubernetes example manifest surfaces), so those triage entries now
  reference checkov alone. trufflehog is unaffected.

### Changed

- **README migrated to the codified org README shape.** Header stack
  reordered to logo / h1 / grabber / three-row badge wall / thick rule,
  with the badge wall regrouped into identity (version, platforms,
  license), quality/security (CI, OpenSSF Scorecard, OpenSSF Best
  Practices, qlty maintainability, Codecov coverage, nightly fuzz), and
  release-critical warnings placed after the rule. Adds the qlty
  maintainability badge and swaps the coverage badge to Codecov ahead of
  its upload rollout. Drops decorative emoji from every heading, the
  Contents list, and the Features table's leading icon column, and
  consolidates the previously split Community sections into one with a
  single Issues/Discussions/Discord routing sentence.
- CI runners are pinned to `ubuntu-24.04` instead of `ubuntu-latest`
  across all workflows, Renovate now targets the `dev/v0.9` integration
  branch instead of `main`, and CONTRIBUTING.md describes the actual
  integration-branch flow (it previously claimed a trunk-based flow
  targeting `main`).
- Re-scoped the two CVE-2026-54876 grype suppressions from openssl 3.6.3-r3
  to 3.6.3-r4 after the v0.9.5 image picked up Wolfi's rebuild. The version
  pin fired as designed; the re-review confirmed r4 carries no secfix for
  this CVE and the no-OCSP-consumer rationale still holds.

## [v0.9.5] - 2026-08-16

### Added

- **Privacy-first PostHog telemetry on the public sites.** The marketing and
  docs sites capture versioned pageview, CTA, and Core Web Vitals events
  through a shared cookieless PostHog client behind the CodesWhat proxy — no
  cookies, no persistence, autocapture off, and a CSP restricted to match.
  Vercel Analytics is removed. A new root web CI lane gates the sites with
  contract, build, page-weight, and five-run Lighthouse checks.

### Fixed

- **Cookieless analytics events were dropped at ingestion.** Envelopes left
  the browser well-formed, but PostHog's cookieless mode requires envelope
  fields the client wasn't carrying, so the project ingested zero events.
  The client now sends the fields ingestion requires.
- **Web Vitals events never reached PostHog.** The pinned `posthog-js` slim
  build doesn't construct `webVitalsAutocapture`, so `$web_vitals` was never
  emitted. A Portwing-side buffer built on Next.js `useReportWebVitals` now
  emits at most one complete or five-second partial envelope per page load,
  keyed by the same canonical route identity as the emitted events, with the
  reporter scoped to the initial page load so SPA navigations stay independent.

### Changed

- README Star History section now includes a live [Warpchart](https://warpchart.dev/r/CodesWhat/portwing) growth chart alongside the existing chart.
- **Grype suppressions re-scoped after the Wolfi docker-compose bump.**
  Wolfi's docker-compose moved to v5.4.0, un-matching the version-pinned
  GO-2026-5932 ignore for the bundled binary (code-scanning alert 191). The
  shipped binary was re-audited — `x/crypto/openpgp` is still not linked —
  and the ignore re-scoped to x/crypto v0.54.0. The GO-2026-5841
  `klauspost/compress` entry was dropped as dead config: the binary now
  embeds v1.19.1, past the advisory's v1.18.7 fix line.
- **OpenSSL OCSP client leak suppressed pending a Wolfi fix.** CVE-2026-54876
  (libcrypto3/libssl3 3.6.3-r3) is a memory leak in OpenSSL's opt-in TLS
  client OCSP response checking. Nothing in the image can enable it — the Go
  binaries don't link libssl, and busybox/wget contain no OCSP code — and no
  fixed Wolfi package exists yet. The ignore is version-scoped so the
  eventual Wolfi openssl bump forces re-review, with a hard review date of
  2026-09-15.

### Security

- **Rebuilt with Go 1.26.6.** The v0.9.4 image was built with Go 1.26.5,
  whose stdlib has since accumulated eight high-severity advisories
  (GO-2026-5026, -5942, -5972, -6088 through -6091, -6218), all fixed in
  1.26.6. This release's binaries and image embed the patched toolchain.

## [v0.9.4] - 2026-08-12

### Fixed

- **The monthly benchmark, weekly soak, and monthly mutation jobs could not
  report failure.** Each piped its run into `tee`, and GitHub's default step
  shell is `bash -e {0}` — `-e` without `-o pipefail` — so the step took
  `tee`'s exit code and went green no matter what the tool underneath did.
  The benchmark job had been silently timing out for roughly three months
  behind that mask. All three steps now set `shell: bash`, which turns on
  `pipefail`. The fuzz jobs were already correct; they capture
  `${PIPESTATUS[0]}` by hand.
- **The commit-message gate could never fail.** The `💬 Commit Message` job is
  a required status check, but carried `continue-on-error: true` and only
  emitted a `::warning::` on a bad subject, so a malformed commit message
  passed a check that existed to reject it. It now errors and exits non-zero.

### Changed

- **Grype vulnerability suppressions re-reviewed.** Every entry had passed
  its stated review date. Each was re-checked against the current advisory:
  nine no longer applied and were deleted outright, and the nine that remain
  carry a specific justification and a real next-review date instead of a
  lapsed one.
- **README badges corrected.** The Go Report Card badge was dead and is
  gone, the integration-test workflow now has a badge, and the container
  image size was stated as ~10 MB in two places when it is ~47 MB.

## [v0.9.3] - 2026-08-11

### Changed

- **Commit convention migrated from gitmoji to plain Conventional Commits.**
  The commit-msg validator, the git hook, and the CI commit-check workflow
  all moved to the new convention. `release-cut`'s bump-math grammar was
  hardened to parse the full commit header, so subjects like `urgent!:` no
  longer falsely trigger a major version bump. CI's commit check now
  delegates to the same shared validator script the hook uses, instead of
  duplicating the logic.
- **Renovate dependency updates applied.** `biome`, `turbo`, `@types/react`,
  `@types/node`, `postcss`, `typescript`, and `@types/react-dom` were bumped
  to their current pinned versions, and a stale `wolfi-base` digest
  reference in `Dockerfile.release` — missed when `Dockerfile` got the same
  bump — was corrected.

### Fixed

- **Lockfile regenerated to restore cross-platform optional dependencies.**
  The lockfile only carried resolved entries for the `darwin-arm64`
  platform, so `npm ci` on Linux CI builders never installed
  `lightningcss`'s native binaries, breaking website deploys. A full
  regeneration restores the complete platform matrix.

## [v0.9.2] - 2026-08-04

### Changed

- **Dependency sweep.** Every pinned GitHub Action moved to its current
  release, including the `actions/checkout` and `actions/setup-go` v7 majors
  (ESM migrations; the checkout v7 fork-ref restriction does not apply because
  no workflow uses `pull_request_target` or `workflow_run`). The
  `cgr.dev/chainguard/wolfi-base` digest, the macOS runner the Homebrew cask
  gate uses (`macos-15` → `macos-26`), the docs/website npm tree,
  TypeScript 7, Next 16.3, `@types/node` 26, and npm 12 are all current.
  TypeScript 7 removed `baseUrl`, so `docs/tsconfig.json` now uses the
  `paths`-only form the website config already used, and `engines.node` states
  npm 12's actual requirement instead of a looser `>=22.0.0`. The dead
  `js-yaml` override was dropped — nothing in the tree depends on it. Renovate
  no longer reports `google/uuid`, `gorilla/websocket`,
  `class-variance-authority`, or `clsx` as abandoned; they are stable by
  design, not unmaintained.
- **Versioned competitive landscape.** Added a primary-source comparison of
  Portainer Agent, Komodo Periphery, Arcane Agent, Hawser, Docker-native access,
  socket proxies, and adjacent agents. Corrected stale Komodo authentication
  and edge-mode claims, added Arcane to the website, separated agent features
  from Drydock controller responsibilities, and recorded pre-v1 gates,
  candidate work, and explicit security non-goals.

### Security

- **`X-Real-IP` is now validated before it can key the rate limiter.**
  `clientIP` required every hop of an `X-Forwarded-For` chain to parse as an IP
  address, but returned the `X-Real-IP` fallback header verbatim. Behind a
  configured trusted proxy, a caller could therefore send a distinct arbitrary
  string per request, mint a fresh limiter bucket each time, and walk past the
  10-failures-per-minute throttle on the authentication path — and write that
  same arbitrary string into audit records as the actor. The fallback now
  applies the same rules as the chain walk: the value must parse as an IP and
  must not itself be a trusted proxy, otherwise the direct peer is used.
- **Compose env-file lookup is now contained by `os.Root`.** `buildCommand`
  checked for a stack's `.env.drydock` with a plain `os.Stat`, which follows
  symlinks. A symlink planted at that path by any means other than Portwing's
  own writer (which already refuses to create symlinks) would have been
  resolved outside `STACKS_DIR` and passed to `docker compose --env-file`. The
  existence check now goes through `os.Root`, matching the containment the
  stack-file writer already used, and non-regular files are ignored. Closes the
  `go/path-injection` scanning alert.
- **Edge exec resize failures no longer log unsanitized values.** The initial
  `ResizeExec` failure path logged `execID` and the error without
  `applog.Sanitize`, the only such call in `internal/edge/tunnel.go`. Closes the
  `go/log-injection` scanning alert.

## [v0.9.1] - 2026-08-01

### Fixed

- **Public website and package metadata no longer point to a protected Vercel
  team alias.** Canonical URLs, documentation links, agent discovery metadata,
  native package metadata, and the Homebrew cask now use the public
  `portwing.codeswhat.com` domain. The release contract rejects the protected
  fallback alias on active publication surfaces.

## [v0.9.0] - 2026-08-01

### Added

- **Controller-owned Drydock watcher and update execution.** The `docker`
  watcher descriptor now declares `transport: "docker-api"`,
  `execution: "controller"`, and `events: "portwing"`, telling Drydock to run
  its native watcher and update trigger through Portwing's authenticated Docker
  proxy while Portwing remains the lifecycle-event source. Standard Mode uses
  the HTTP proxy; Edge Mode uses correlated WebSocket `request`/`response`
  messages. Edge connections now send `dd:component_sync` before
  `dd:container_sync` so the controller establishes ownership before ingesting
  raw inventory, and Portwing advertises no remote trigger. Full feature
  compatibility requires Drydock `v1.6.0-rc.11` or later; the additive
  descriptor fields do not change `DrydockCompat` (`1.4.0`).
- **Edge audit export.** Edge Mode now serves the same cursor-based
  `GET /_portwing/audit/export` NDJSON exporter as Standard Mode on its private
  operations listener. The Edge route intentionally has no inbound
  authentication, so the documentation and Kubernetes example now treat the
  listener as a sensitive trust boundary and restrict it to the monitoring
  workload with a headless Service and NetworkPolicy.
- **Edge operations bind defaults to loopback.** Because Edge health, metrics,
  and audit export intentionally have no inbound authentication, Edge Mode now
  defaults `BIND_ADDRESS` to `127.0.0.1`. Operators must explicitly choose a
  broader address for an isolated container or Kubernetes monitoring network;
  Standard Mode retains its `0.0.0.0` default for inbound controller traffic.

- **Edge exec + sockguard example.** `examples/docker-compose.edge-with-exec.yml`
  pairs Portwing's edge mode with sockguard's `portwing-with-exec.yaml` preset
  (`examples/sockguard-with-exec.yaml`), for deployments where Drydock's edge
  exec feature needs to reach through the sockguard proxy. The plain
  `docker-compose.with-sockguard.yml` / `sockguard.yaml` pairing still denies
  all exec by design.

### Fixed

- **Exec/Docker API errors now include the daemon or proxy response body.**
  Non-2xx responses from the Docker daemon (or a filtering proxy like
  sockguard) previously surfaced as a bare `docker error (status N)`,
  discarding the response body. `CreateExec`, `StartExec`, `ResizeExec`,
  `InspectContainer`, and the other Docker API calls in
  `internal/docker/client.go` now read a bounded slice of the body and
  include its message, so a sockguard denial like `exec denied: no commands
  are allowlisted` reaches the caller instead of a bare status code. The
  edge exec `failStart` path already forwards `err` into the `exec_end`
  reason sent to the controller, so the enriched message now reaches Drydock
  too. `extractDockerErrorMessage` now also reads sockguard's `reason`
  field — sockguard's detailed denial cause (populated only when
  `deny_verbosity` is `verbose`) lives there, not in `message`, which is
  always the generic `request denied by sockguard policy` sentence.
- **Authenticated compatibility checks no longer drop credentials.**
  `scripts/drydock-compat-check.sh` now preserves the configured token for its
  expected-404 and SSE probes instead of accidentally sending an empty value.

### Changed

- **Drydock live compatibility gate expanded to 35 checks.** The live suite
  now asserts the exact `transport=docker-api`, `execution=controller`, and
  `events=portwing` watcher markers plus empty trigger discovery, alongside the
  authenticated 404/SSE coverage.
- **Release and verification surfaces aligned.** Current-version examples now
  target v0.9.0, the compatibility matrix separates wire compatibility from
  the Drydock feature minimum, release verification documents the actual
  per-archive SBOM/checksum/provenance model, and package/website links use the
  controlled `getportwing-codeswhat.vercel.app` domain.

## [v0.8.1] - 2026-07-28

### Fixed

- **Native-install version command.** `portwing version` now prints the
  GoReleaser-injected version and exits before loading configuration or
  contacting Docker, so Homebrew, deb, and rpm installs can be verified on a
  clean host.
- **Native-package release verification.** The hardened verification runner
  now permits the pinned cosign installer to download from `github.com`,
  allowing package signature and clean-container install checks to run.

## [v0.8.0] - 2026-07-28

### Added

- **Mode-aware operations endpoints.** `/health` is now process-only liveness,
  while `/ready` and its `/_portwing/health` compatibility alias report mode,
  version, uptime, Docker state, and edge-controller state. Edge mode exposes a
  private operations listener with the same build/host/container metrics as
  standard mode plus controller connection, reconnect, and backpressure
  series.
- **Cursor-based audit export.** `GET /_portwing/audit/export` streams the
  stable ring-buffer schema as oldest-first NDJSON, with cursor/window headers
  and explicit 409 responses for overwritten history or a restarted agent
  generation. Prometheus now reports audit ring, sink, and export health.
- **Runnable observability topologies.** The Compose and Kubernetes examples
  cover standard and edge modes, TLS/bearer or Ed25519 authentication,
  liveness/readiness probes, authenticated/private Prometheus scraping, and a
  digest-pinned Fluent Bit audit-forwarding sidecar.
- **Continuous Drydock edge logs.** `dd:container_log_request` now supports a `stream:true` mode with correlated stdout/stderr chunks, explicit end/error frames, and controller-initiated cancellation. Portwing admits at most 128 live log readers, skips Docker frames larger than 256 KiB, and relies on the existing bounded edge send queue so a stalled controller is evicted rather than consuming memory without limit.
- **Cross-repo fleet-soak target.** The mock Docker daemon now supports real exec hijacks and sustained multiplexed log output so Drydock can run Portwing processes through reconnect storms, concurrent exec, continuous logs, and controller backpressure.
- **Native package channels.** GoReleaser now builds individually keyless-signed and checksummed `deb`/`rpm` packages for every supported Linux architecture, publishes stable macOS archives through `CodesWhat/homebrew-tap`, and gates releases on clean-container package installs plus a macOS Homebrew smoke test. Prereleases do not update the stable cask.

### Changed

- **Container healthchecks now mean liveness.** All image variants probe
  `/health` instead of dependency readiness and automatically select HTTP or
  HTTPS from `TLS_CERT`, preventing Docker/controller outages from causing
  container restart loops.
- **Drydock wire objects track the current controller schema.** Drydock adapter responses and events now serialize nested registry, tag, digest, update-kind, and runtime-detail objects without changing the generic REST adapter's simpler public model.
- **Edge mode is production supported.** Project docs, the documentation site, and getportwing-codeswhat.vercel.app now describe the stable `portwing/1.0` contract and Drydock 1.6's default-on endpoint; Drydock 1.5 still requires `DD_EXPERIMENTAL_PORTWING=true`.
- **Real fleet evidence.** An eight-agent, 45-second local gate completed 48 concurrent exec sessions, recovered from two reconnect storms and a forced slow-consumer reconnect, and stayed within its 128 MiB aggregate agent-RSS and 64 MiB controller-heap growth budgets.

## [v0.7.1] - 2026-07-28

### Fixed

- **Security scanner findings and log injection hardening.** Untrusted values written by the HTTP server, edge tunnel, Docker client, drydock adapter, and audit logger are now sanitized before reaching structured logs, and Ed25519 verification capacity is reserved atomically. Vulnerable website/docs dependencies were upgraded, generated CSP hashes were refreshed, and narrowly scoped Grype exclusions for unreachable OpenPGP and Docker Compose code now have CI guards that fail if either package becomes imported or linked into the shipped binary.

## [v0.7.0] - 2026-07-20

### Added

- **Edge log/delete request correlation**: the `dd:container_log_request` / `dd:container_log_response` and `dd:container_delete_request` / `dd:container_delete_response` pairs now carry an optional `requestId` that the agent echoes back on the response. This lets a controller correlate concurrent requests for the same container by id instead of matching responses in arrival order. This is an agent-side enablement: the Drydock controller must be updated to read the echoed `requestId` to benefit — its current FIFO-per-container fallback (which mismatches two in-flight requests for the same container) keeps working unchanged until then.
- **Edge log options**: `dd:container_log_request` now honors `follow` and adds a `timestamps` field. `timestamps` prepends an RFC3339 timestamp per line. Because the response is a single buffered message, `follow` is served as a bounded live window (the daemon is asked to end the stream a few seconds out, via a Unix-timestamp `until`) rather than an indefinite stream — continuous tailing still uses the generic `request`/`stream`/`stream_end` path against `GET /containers/{id}/logs?follow=1`. Drydock does not send these options over the edge path yet; the agent honors them when a controller does.
- **Edge reconnect classification**: a hello rejection with a terminal code (`ed25519-required`, `unknown-key`, `bad-signature`, `protocol-mismatch`, `no-auth`, `invalid-agent-name`, `parse-error`, `expected-hello`, `agent-name-claimed`) now makes the agent exit with an actionable error — a distinct `fatal connection error, not retrying` log — instead of silently reconnecting forever inside the process; timing/capacity codes and any unrecognized code are still retried with backoff. Previously every rejection, including a revoked key (`unknown-key`), retried indefinitely. Note: under a container restart policy (e.g. `restart: unless-stopped`) the container may still restart after the agent exits, so alert on the fatal log line or the restart count rather than assuming the process stays down.

### Fixed

- **Security hardening pass (PW-SEC-001–010).** Standard mode now fails closed without credentials, with separate explicit opt-ins for loopback and remote unauthenticated development. Ed25519 HTTP signature version 2 covers the escaped path and exact raw query; legacy signatures are query-free only. Cold Argon2id verification is capped at two agent-wide derivations and two in-flight attempts per IP, raw-token verifiers retain only fixed-size digests, and credential files are validated as regular files with safe Unix permissions on the opened descriptor. Enrollment bodies are capped at 64 KiB with malformed-request abuse accounting, Compose uploads use symlink-resistant `os.Root` writes, partial TLS configuration fails at startup, audit-copy claims now distinguish local append-only logging from external tamper evidence, and the exported website/docs routes ship generated CSP plus browser security headers. Every from-source Docker builder now uses the patched Go 1.26.5 toolchain, removing the last High-severity finding from the container scan.

- **Corrupted edge log output**: `dd:container_log_response.logs` now strips Docker's 8-byte multiplexed stream-frame headers for non-TTY containers (the same de-muxing the HTTP `/logs` route does) while passing a TTY container's raw stream through unchanged, so logs are plain text instead of text interleaved with binary frame headers (non-TTY) and are no longer garbled by demuxing a header-less stream (TTY).
- **Kubernetes example manifests**: `examples/kubernetes/standard.yaml` and `edge.yaml` mounted the Compose stacks directory (`/data/stacks`) as an `emptyDir`, which Kubernetes wipes on pod recreation — silently breaking `down`/`ps`/`stop`/`restart`/`logs` for every stack a prior `up` had deployed. Both now use a `hostPath` volume (with a note to pre-create it owned by UID 65532, since `fsGroup` does not apply to `hostPath`). The edge manifest's `portwing keygen` setup command was also missing its `> portwing_ed25519.pem` redirect, leaving the following `kubectl create secret --from-file=…` step referencing a file that was never written.

### Removed

- **Dead `DOCKER_HOST` config surface**: the top-level `DOCKER_HOST` environment variable and the corresponding `Config.DockerHost` field never had a consumer — Portwing only ever dials the Docker daemon over the Unix socket (`DOCKER_SOCKET`). Documentation is now unix-socket-only; the unrelated `DOCKER_HOST` entry in the Compose child-process env var denylist (which blocks a stack from redirecting the daemon a compose operation targets) is unchanged.

### Changed

- **Edge-mode setup examples fixed.** The README and Watchtower-migration edge-mode compose snippets showed a token-only credential, which fails to start — `PRIVATE_KEY_FILE` has been mandatory for edge mode since v0.5.0 (config load errors when `DRYDOCK_URL` is set without it). Both now generate and mount an Ed25519 key, and the incorrect "falls back to Standard mode" claim is removed (a missing key in edge mode is a fatal startup error, not a fallback).
- **Docs and website synced to v0.6.0.** Refreshed stale v0.5.x/alpha version badges, `cosign` verification examples, the marketing-site hero version and roadmap, and the "Hardened Runtime" copy (which still described the pre-0.6.0 root-by-default behavior). Corrected the `SECURITY.md` signed-request body cap (1 MB, not 64 MB) and its supported-versions table, and pointed the `security-model.md` control list at the docs site's fuller, independently numbered set.
- **SPEC.md gaps filled.** Moved the edge hello-rejection classification under Edge Mode Reconnection (§13.1) where it belongs, and documented the `GET /api/watchers/:type/:name` and `GET /api/log/entries` routes, the optional `exec_start` `tty` field, and the `RuntimeDetails` wire shape (including the 0.6.0 `env` field).
- **OpenAPI spec completeness.** `api/openapi.yaml` now documents the `GET /_portwing/audit` and `POST /_portwing/mcp` agent endpoints, the `GET /api/watchers/{type}/{name}` and `GET /api/log/entries` Drydock-compat routes, the `dd:watcher-snapshot` SSE event, the `timestamps` log query parameter, the `404`/`409` responses on `DELETE /api/containers/{id}`, and the previously-missing `digest`/`link`/`timestamp` container-result fields. The `info.version` and example version strings were bumped to 0.6.0.
- **Docs-site drift corrected.** Fixed the `GET /_portwing/audit` response example (`ts` key, no `level`/`msg`), the `portwing_auth_failures_total` reason-label values (`bad_token`/`no_credentials`/… rather than `bad-token`/`missing-token`), the generic-adapter capabilities list, the audit `key_id` sample format, the "core fields" audit table, and remaining stale `0.1.0`/`0.3.0` example version strings across the audit-logging, observability, standalone-mode, and api-reference pages.
- **Process docs corrected.** `CONTRIBUTING.md` now describes the actual trunk-based flow (all PRs branch from and target `main`; there is no `dev/*` branch), `RELEASING.md` no longer claims a `BREAKING CHANGE` footer triggers a major bump (the release-cut workflow only reads commit subjects), `Dockerfile.armv7`'s header comment points at the real unified `Dockerfile.release`, and `SPEC.md`'s container-image package list is split into its accurate Wolfi and Alpine variants.
- **`FuzzEnvelope` added to every fuzz tier.** The wire-envelope fuzzer (`internal/protocol`), which exercises the `portwing/1.0` parser on the untrusted edge-WebSocket input path, existed but was wired into none of the coverage tiers. It now runs in the `ci-verify.yml` smoke tier, the nightly and monthly deep-fuzz matrices, and the lefthook pre-push hook, and is listed in the CONTRIBUTING local-fuzz instructions.

## [0.6.0] - 2026-07-10

### Added

- **Agent info in the Drydock UI**: the `dd:ack` event now reports real host memory (`memoryGb`, read from `/proc/meminfo` with no cgo, rounded to one decimal GiB; 0 on non-Linux hosts), the agent's `logLevel`, and its `pollInterval` (as a Go duration string), so standard-mode agents no longer show 0 GB / blank runtime details in Drydock.
- **Edge-mode container deletion**: added the `dd:container_delete_request` / `dd:container_delete_response` wire message pair so Drydock's edge-mode `AgentClient.deleteContainer()` can remove containers over the WebSocket tunnel, matching the existing `dd:container_log_request` support for logs.
- **Container environment variables**: `RuntimeDetails` now includes `env` (`[]{key, value}`), parsed from Docker's `Config.Env`, matching Drydock's `ContainerRuntimeEnv` shape. Redaction of sensitive values remains Drydock's responsibility.
- **`COMPATIBILITY.md`**: canonical cross-repo version matrix (portwing × Drydock × sockguard preset × wire-compat constant) at the repo root.

### Fixed

- **Edge-mode hello rejection diagnostics**: when the Drydock controller rejects an agent's hello (bad signature, unknown agent, etc.), the agent now logs and surfaces the controller's `code` and `message` instead of a generic "expected welcome, got \"error\"" message.

### Security

- **Go toolchain bumped to 1.26.5 and `golang.org/x` dependencies refreshed** to clear published advisories. `go1.26.5` fixes the reachable `crypto/tls` vulnerability GO-2026-5856 (CVE-2026-42505) — called from the HTTPS server, the Docker client, and the banner writer — and the `os.Root` symlink-handling issue GO-2026-4970 (CVE-2026-39822). `golang.org/x/crypto` is updated 0.53.0 → 0.54.0 and `golang.org/x/sys` 0.46.0 → 0.47.0. The remaining osv-scanner finding, GO-2026-5932 in `golang.org/x/crypto/openpgp`, is unreachable (the agent imports only `x/crypto/argon2`) and has no fixed version, so it is triaged out in `.qlty/qlty.toml` rather than chased.
- **CI egress lockdown**: every workflow job now runs harden-runner with `egress-policy: block` and a per-job `allowed-endpoints` allowlist (24 jobs across 11 workflows) — previously all jobs ran in audit mode, which logs but does not stop exfiltration. Allowlists were derived from harden-runner audit telemetry across recent runs of every workflow, cross-checked against StepSecurity's recommended per-job policies, and adversarially reviewed per file (notably: `sum.golang.org` is allowed only for jobs that `go install` a tool outside the repo's `go.sum`; Docker Hub's dual CDN hostnames are both listed for image-pulling jobs; speculative endpoints were dropped). A compromised action or dependency can no longer phone home from CI.

### Changed

- **BREAKING: the container image now runs as the non-root `portwing` user (UID 65532) by default.** Previously the agent ran as root inside the container and could open the host Docker socket implicitly; deployments must now grant the socket's group explicitly — `group_add: ["${DOCKER_SOCK_GID}"]` in compose, `--group-add $(stat -c '%g' /var/run/docker.sock)` with `docker run`, or `supplementalGroups` in Kubernetes (the shipped k8s manifests already ran non-root and need no change). Mounted credential files must be readable by UID 65532 (`chown 65532:65532` + `chmod 0400`). `/data/stacks` and `/home/portwing` are pre-owned by the user so read-only-rootfs deployments and volume initialization keep working, and `DOCKER_CONFIG` defaults to `/tmp/.docker` so `docker login` during compose deploys works with a read-only root filesystem. `user: "0:0"` restores the old behavior. All examples and docs updated; this closes the last open finding from the June security audit.
- **Hermetic artifact builds**: `setup-go` caching is disabled in the release workflow and the GoReleaser config check, so no restored module/build cache can influence published artifacts. This clears zizmor's cache-poisoning findings at the root, and the now-redundant suppression config (`.github/zizmor.yml`, whose rationale predated the repo going public) is deleted — the workflow audit runs suppression-free.

## [0.5.1] - 2026-07-03

### Changed

- **Coverage reporting moved from Codecov to Qlty Cloud.** Part of the org-wide consolidation onto Qlty (one vendor for code quality and coverage). CI now publishes the Go coverprofile to Qlty Cloud via GitHub OIDC — no stored coverage token — and enforces a vendor-free statement-coverage floor (96%) with `go tool cover`, replacing the Codecov project ratchet and `codecov.yml`. A coverage badge was added to the README.
- **Blocking `qlty check` gate in CI.** A new CI job fails the build on any new qlty finding (shellcheck, hadolint, markdownlint, yamllint, and friends), with the linter configs (`.qlty/qlty.toml`, `.markdownlint.json`, `.yamllint.yml`) checked in and the existing scripts and Dockerfiles cleaned up to pass it. Standardizes the quality tooling with the sibling CodesWhat repos.
- **Marketing and docs sites converted to the shared CodesWhat web shell**, bringing chrome parity with the sibling project sites (CLI demo, comparison hub, OG/share imagery, favicons), and the configured site domain corrected from `getportwing.dev` to the controlled `getportwing-codeswhat.vercel.app` fallback. Source-only — nothing is deployed yet.

### Fixed

- **Spurious edge compat-level mismatch warning**: the `welcome`-frame `serverCompatLevel` was compared to the agent's compat level as an exact string, so any minor/patch difference (e.g. Drydock's `1.4` vs the agent's `1.4.0`) logged a "controller compat level mismatch" warning on every connect. The comparison is now major-version-only, matching Drydock's semantics.
- **Container-poll startup/shutdown race**: `ListenAndServe` created the poll context and wrote the cancel field after startup, racing a concurrent `Shutdown` that reads it — a shutdown arriving early could also observe nil and leak the polling goroutine. Both fields are now set once at construction and never reassigned.

## [0.5.0] - 2026-06-23

### Added

- **Application/request Prometheus metrics**: `/metrics` and `/_portwing/metrics` now also expose `portwing_http_requests_total{method,code}`, `portwing_http_request_duration_seconds` (histogram), `portwing_http_requests_in_flight` (gauge), `portwing_auth_failures_total{reason}`, and `portwing_rate_limited_total`. The endpoints and their existing build/host/per-container series are unchanged.
- **Audit ring buffer and `GET /_portwing/audit`**: setting `AUDIT_BUFFER_SIZE` (default 256, 0 disables) retains the most recent audit records in memory for pull-based retrieval at the new authenticated endpoint `GET /_portwing/audit`, which returns `{"records":[...],"count":N}` newest-first with an optional `?limit=N` query parameter. The buffer is independent of `AUDIT_LOG` and works even when the slog sink is off. The JSON record schema is unchanged (ts/event/actor/method/path/outcome/status/duration_ms plus event-specific fields).
- **Kubernetes deployment examples**: hardened DaemonSet manifests for standard and edge mode under `examples/kubernetes/` (read-only rootfs, dropped capabilities, non-root, node-socket mount, health probes).
- **Broadened test coverage**: a fuzz target for the wire `Envelope` parser (`FuzzEnvelope`), HTTP handler tests for the server (auth wrap, compose body limit, MCP method gating), drydock `HandleMessage` branch tests, and compose `validateRequest` injection-vector tests. A second cross-package unit backfill (edge wire contract, docker client/compose/events, config, metrics, server, generic, pool, drydock adapter) lifts overall coverage from ~46% to ~70%.
- **Configurable exec TTY**: the edge `exec_start` frame now honors a `tty` field, letting the controller request a non-TTY exec; it defaults to `true` when the field is absent, preserving the previous always-TTY behavior.
- **Codecov coverage ratchet**: CI uploads `coverage.out` to Codecov on every run, and `codecov.yml` enforces a no-regression project gate (`target: auto`, 1% wobble) plus an 80% patch gate on new/changed lines. The fuzz/soak/integration tiers are excluded from the accounting, so the number is a floor.

### Security

- **Pre-auth request body cap**: signed (Ed25519) requests are buffered through `http.MaxBytesReader` at 1 MB before signature verification — previously a 64 MB `io.LimitReader` with no read timeout, which let a slow-drip sender hold a large per-connection buffer before authenticating. Over-limit bodies now get 413. The exec (10 MB) and MCP (1 MB) limits are unchanged.
- **Registry-credential and proxy-parameter validation**: compose `registryAuth.server` must be a valid `https` URI before `docker login` runs (blocks redirecting a shared registry credential to an attacker-controlled host); container-log `since`/`until` and the other log query params are built with `url.Values` rather than string concatenation (blocks `&follow=1`-style injection that could pin an indefinitely blocking stream); container IDs/names are validated against the Docker charset before they are interpolated into Docker API paths.
- **Private signing-key permission check**: `PRIVATE_KEY_FILE` is rejected when it is group/world-accessible (looser than 0600), matching the existing `authorized_keys` check.
- **Outbound TLS posture**: the edge controller dial pins `MinVersion: TLS 1.2` (matching the inbound server), warns when `TLS_SKIP_VERIFY=true`, and refuses to send an unauthenticated hello when Ed25519 signing fails and no token fallback is configured (previously a silent downgrade).
- **Docker daemon error bodies are no longer forwarded to clients**: non-2xx Docker responses surface a generic `docker error (status N)` to API/MCP callers while the raw body is logged server-side; the MCP log demuxer also caps per-frame allocation at 256 KiB.
- **Nonce-cache behavior documented**: `SECURITY.md` now describes the replay window and fail-open-when-full semantics of the nonce LRU and why it is not reachable by an unauthenticated caller.

### Fixed

- **Exec terminal resize was permanently broken in edge mode**: post-startup resizes were sent to Docker using the controller's exec ID instead of the Docker-assigned exec instance ID, so every resize after the initial one 404'd. The session now records the Docker exec ID and uses it for resizes.
- **Exec resize no longer blocks the read pump**: `HandleResize` previously ran the Docker resize round-trip (up to ~450 ms of retries) inline on the WebSocket read pump, stalling pings and every other session. Resizes are now enqueued onto the same single per-session input drainer as keystrokes, preserving order and keeping the read pump free.
- **Exec sessions no longer leak across reconnects**: every live exec session is torn down when a controller connection ends, and the per-session goroutines recover from panics instead of taking down the agent process.
- **Goroutine lifecycle on shutdown**: the container-poll loop, the SIGHUP reload goroutine, and the rate-limiter / nonce-cache cleanup tickers now stop on shutdown, and the standard-mode audit log file is flushed and closed.
- **Container refresh no longer issues a Docker inspect per container every poll**: the periodic inventory refresh caches the built container and re-inspects only when the list entry's state/status/image changes (initial inventory still inspects every container).
- Removed two dead struct fields (`SSEClient.done`, `Collector.prevTime`); constrained the MCP route to `POST`; switched several `io.EOF` string/`==` comparisons to `errors.Is`; pooled the 32 KiB proxy stream buffer; and dropped an unnecessary `[]byte`→`string` copy on the request-body path.
- **Edge client aligned with the Drydock controller wire contract**: an Ed25519 hello-signing failure is now fatal instead of silently falling back to a token hash and reconnecting forever against a controller that only accepts Ed25519; a 404 on the WebSocket upgrade fails fast (naming `DD_EXPERIMENTAL_PORTWING` as the likely cause) rather than retrying indefinitely; the `welcome` frame is parsed so the agent honors the controller's `pollInterval` and warns on a `serverCompatLevel` mismatch; and inbound `error` frames are surfaced in the read pump instead of being dropped to the adapter default.

### Changed

- **Security-model docs truthed up**: removed fabricated `CVE-2026-*` identifiers and a fake "Arcane Docker Manager" advisory from `docs/security-model.md` and the docs-site `security-model.mdx`, replacing them with described vulnerability classes; corrected the Compose-guard control reference to "Control 8 — Compose input guards"; fixed a recurring "misonfigure" typo; and synced stale version strings. The marketing comparison now lists edge mode as early-access (Drydock 1.5+) instead of planned.
- **Tooling**: enabled the `unused` linter in `.golangci.yml`, pinned GoReleaser to an exact release (`v2.16.0`) instead of the floating `~> v2`, and converted `interface{}` to `any` across the codebase.
- **Edge mode now requires `PRIVATE_KEY_FILE`.** The Drydock controller is Ed25519-only and rejects token-only agents, so the agent fails fast at startup when running in edge mode without a signing key instead of looping on a rejected hello. **Breaking for token-only edge deployments:** provision a `PRIVATE_KEY_FILE` (and enroll its public key) before upgrading. Standard mode is unaffected.

## [0.4.0] - 2026-06-22

### Added

- **Tier-3 monthly deep fuzz**: `quality-fuzz-monthly.yml` gives each of the five fuzz targets a 1-hour budget on the first of the month (dispatchable to longer budgets before a release), completing the smoke → nightly → monthly fuzz tiering. Crash corpora retain for 180 days.
- **Weekly soak test**: `quality-soak-weekly.yml` runs the agent (generic adapter) against a mock Docker upstream under a sustained loadgen mix — inventory/version/proxy reads plus SSE subscriber connect/hold/disconnect churn — and fails if its resident set grows past a configurable budget (64 MiB default) over a multi-hour soak. New harness under `benchmarks/cmd/{mockdocker,loadgen}` driven by `scripts/soak.sh`. Catches the long-lived-agent leak profile the unit/integration/fuzz tiers don't.
- **Monthly benchmark tracking**: Go benchmarks on the per-request hot paths (auth middleware, Argon2id verify — cold derivation vs. warm SHA-256 cache, client-IP extraction, rate limiter) and the parse paths (PHC, image-ref, Drydock labels, trusted-proxy CIDRs, MCP dispatch). `quality-bench-monthly.yml` reruns them with `-benchmem -count=5` on the first of each month and retains the results for 90 days so a ns/op or allocs/op regression shows up month over month. Completes the test-posture parity with sockguard.
- **Edge tunnel test harness**: a dedicated unit-test harness for the edge WebSocket tunnel — an in-memory controller/agent WebSocket pair plus a consumer-side `dockerAPI` seam so the exec sessions and request fan-out run against a scripted fake Docker daemon with no live socket. Covers hello signing, request dispatch and concurrency rejection, the exec-session lifecycle (start/input/resize/output/end), ordered input replay, and send-path eviction. Lifts `internal/edge` exec/dispatch coverage from effectively zero to ~54%.

### Fixed

- **Edge exec input ordering**: `exec_input` that arrived immediately after `exec_start` could be dropped, because the session was only registered after the Docker `CreateExec`/`StartExec` round-trip completed. The session is now registered synchronously up front and early input is buffered in arrival order by a single per-session writer goroutine, then replayed once the exec connection is live — keystrokes typed before the shell comes up are no longer lost or reordered.
- **Edge outbound backpressure**: every sender (exec output, request/stream responses, metrics, pings) previously wrote the WebSocket directly under one mutex with no write deadline, so a single slow or wedged controller could head-of-line-block every session, stall the read pump, and hang the agent indefinitely. Outbound frames now funnel through a single `sendPump` goroutine fronting a bounded queue with a per-frame write deadline; a controller that can't keep up is evicted and reconnected rather than dropping frames (which would hang a request or corrupt a stream).
- **Grype container image scan**: the scheduled image scan failed on a stale cached rootfs. The scan now rebuilds the Wolfi rootfs without the BuildKit layer cache so weekly/manual runs pick up current packages, and `.grype.yaml` carries a scoped ignore for `GO-2026-4610` only where it is embedded in `/usr/bin/docker-compose` (a Windows Docker CLI plugin search-path advisory that does not apply to the Linux image). Also cleared the gosec `G115` finding in the mock Docker benchmark with a constant-safe log-frame length.

### Changed

- **Standardized dependency/CVE scanning on Grype + govulncheck; Snyk stays off Portwing.** Snyk's GitHub SCM integration scans the full Go *module requirement graph* (`go mod graph`) instead of the compiled build graph, so it flags advisories in modules that transitive deps merely *require* but the binary never links in (nothing in `go list -deps ./...`, nothing reachable per govulncheck, clean under Grype). That's a methodology gap, not staleness, so it's being decommissioned org-wide. Portwing never wired Snyk into the repo (no `.snyk` policy, no workflow step, no README badge), so there was nothing to strip out on the repo side. govulncheck (Go call-graph reachability) and Grype (the built image's binary build-info, plus `go.mod`/`go.sum` and the npm lockfiles) already cover dependencies accurately. The existing weekly scan is consolidated into `security-grype.yml`, which now also runs on pull requests (path-filtered to source/deps/Dockerfile/the workflow itself), keeps the weekly cron and manual dispatch, guards the heavy container build off PRs (govulncheck plus the dependency scan give fast PR coverage), gives each scanner a distinct code-scanning `category` so the Grype image and dependency SARIF no longer clobber each other in the Security tab, and runs gosec in report-only mode (`-no-fail`) so its heuristic findings still feed the Security tab without gating the build (CodeQL, Grype, and govulncheck handle the gating).
- **Pinned the Go toolchain to `go1.26.4` and made it the single source of truth for CI.** `go.mod` now carries a `toolchain go1.26.4` directive (it previously declared only `go 1.26.0`), so every build — local, CI, and release — runs on a stdlib past the reachable `crypto/x509` / `net/url` advisories (GO-2026-4599/4600/4601, fixed in 1.26.1) instead of whatever 1.26.x a runner happened to install. Every workflow's `setup-go` step switched from the floating `go-version: "1.26"` to `go-version-file: go.mod`, so the pin now governs the build, the govulncheck/Grype scans, and the release in lockstep — bump the toolchain in one place to move them all. `govulncheck ./...` is clean on 1.26.4.
- **Refreshed pinned base-image digests** via Dependabot: `golang:1.26.4-alpine` (builder) and `cgr.dev/chainguard/wolfi-base:latest` (runtime rootfs) moved to current digests, rebuilding the Wolfi packages with the latest upstream security fixes. Tag pins are unchanged — digests only.

## [0.3.0] - 2026-06-15

### Added

- **Startup banner**: the agent prints a centered truecolor half-block render of the logo plus a one-line `version · mode · adapter` summary at startup. Color is emitted only to a TTY (or under `FORCE_COLOR`) and suppressed under `NO_COLOR`, with ANSI escapes stripped so piped and log output stay clean.

### Changed

- **Renamed to Portwing** (formerly Lookout): the project name, Go module path (`github.com/codeswhat/portwing`), binary, Docker image, and every `lookout`-prefixed identifier are now `portwing`. **Breaking for anyone running a pre-release build:** the auth header `X-Lookout-Token` is now `X-Portwing-Token` (and the Ed25519 request headers `X-Lookout-Key-ID` / `-Timestamp` / `-Nonce` / `-Signature` are now `X-Portwing-*`), and the Prometheus metrics are renamed from `lookout_*` to `portwing_*` — update any clients, scrapers, dashboards, and alert rules accordingly. There is no backward-compatible alias.
- **Release pipeline**: pin GoReleaser to the `~> v2` major line (was `latest`) in both the release workflow and the CI config-check job, so neither can silently jump to a future GoReleaser v3 and to clear the action's "using 'latest' as default version" advisory.
- **Docker release build**: migrate from the deprecated GoReleaser `dockers` + `docker_manifests` blocks to a single `dockers_v2` entry that builds all three platforms (linux/amd64, linux/arm64, linux/arm/v7) in one buildx run and pushes a single multi-arch OCI index per tag. The two per-arch release Dockerfiles are unified into one `Dockerfile.release` that selects Wolfi (amd64/arm64) or Alpine (armv7) by `TARGETARCH`. The published image now also carries a Syft image SBOM attestation, and `:latest` is no longer moved by prereleases.

### Fixed

- **Edge reconnect backoff**: a long-lived edge session that drops now reconnects from `RECONNECT_DELAY` instead of inheriting stale exponential backoff from earlier connect failures (SPEC §13.1).
- **Edge read deadline**: the WebSocket read deadline is now held at a steady-state `max(2·HEARTBEAT_INTERVAL, 60s)` and re-armed on every received message, so a controller that goes silent (stops answering pings) is detected and triggers a reconnect instead of blocking forever (SPEC §13.2).
- **Flaky fuzz smoke / gating CI**: the Go fuzzing harness intermittently failed with a spurious `context deadline exceeded` (no crash, no slow input — verified handlers stay sub-10ms on adversarial inputs). On many-core machines Go fuzzing's default one-worker-per-core saturates every core and starves the coordinator goroutine until a worker misses its sync deadline. Both the pre-push hook and the gating CI fuzz job now cap fuzz worker count to `max(1, min(4, cores-1))` so the coordinator always keeps a core, which *prevents* the starvation; CI additionally retries the residual known `-fuzztime` boundary race once as a backstop (never retrying a real crash).

## [0.2.0] - 2026-06-12

### Added

- **Ed25519 per-request authentication**: signed requests via `X-Portwing-Key-ID` / `X-Portwing-Timestamp` / `X-Portwing-Nonce` / `X-Portwing-Signature` headers, verified against an `authorized_keys` file (`AUTHORIZED_KEYS`). Replay protection via nonce LRU (`NONCE_LRU_SIZE`) and timestamp window (`MAX_CLOCK_SKEW_SECONDS`), SIGHUP hot-reload of the key file, `portwing keygen` CLI subcommand, `X-Portwing-Reason` diagnostic header on 401s, and signed hello for edge mode (`PRIVATE_KEY_FILE`).
- **Key enrollment**: optional single-use `ENROLLMENT_TOKEN` (`POST /api/portwing/enroll`) for bootstrapping the first Ed25519 key — burned on first use, rate-limited, and audit-logged.
- **Repository infrastructure**: hardened CI (SHA-pinned actions, harden-runner, zizmor, actionlint), five Go fuzz targets (60s in CI, 5m nightly), integration suite against a real Docker daemon, weekly vulnerability scans (govulncheck/grype/gosec), monthly mutation testing, OpenSSF Scorecard, CodeQL, Dependabot, and a release-cut → release pipeline with CHANGELOG validation and post-publish verification.
- **Community and policy docs**: CONTRIBUTING, CODE_OF_CONDUCT, SECURITY (threat model + private advisory reporting), RELEASING, AGENTS, issue templates, CODEOWNERS.
- **Deployment examples**: hardened Docker Compose files for standard, edge, and sockguard-layered deployments (`examples/`), all `read_only` + `cap_drop: [ALL]` + `no-new-privileges` with secrets-based tokens.
- **Git hooks**: lefthook pipeline (lint, race tests, govulncheck, fuzz smoke, goreleaser dry-run, workflow checks) and an emoji-conventional-commit message validator.
- **Supply-chain pipeline**: cosign keyless signing of release archives (`checksums.txt.bundle`) and container images — both the per-arch images and the multi-arch manifest lists — CycloneDX SBOM generation via syft, and SLSA build provenance attestation via `actions/attest-build-provenance` (activated on public repositories).
- **Prometheus metrics**: `/metrics` and `/_portwing/metrics` endpoints exposing `portwing_build_info`, container count, and host resource metrics (CPU, memory, disk, network).
- **Argon2id token hashing**: `TOKEN_HASH` environment variable accepts an Argon2id PHC string (OWASP-recommended parameters: m=19456 KiB, t=2, p=1). `TOKEN_HASH_FILE` for Docker secrets support. A SHA-256 success cache keeps per-request cost flat after first verification. `portwing hash-token` CLI subcommand generates PHC strings.
- **Bearer auth**: `Authorization: Bearer <token>` header supported in addition to the `X-Portwing-Token` scheme.
- **`TRUSTED_PROXIES`**: configurable CIDR list for trusted reverse proxies; `X-Forwarded-For` is only honored from trusted sources for rate-limiting.
- **Audit logging**: structured JSON audit log (`AUDIT_LOG` env var) recording auth events (success, failure, rate-limit) with IP, user-agent, method, and path.
- **MCP server**: read-only Model Context Protocol server at `/_portwing/mcp` (Streamable HTTP transport, protocol revision 2025-11-25). Tools: `list_containers`, `inspect_container`, `container_logs`, `host_metrics`, `container_stats`.
- **Generic REST adapter**: headless REST+SSE management API (`internal/generic`) for standalone mode without a Drydock platform connection.
- **Drydock route additions**: `GET /api/log/entries`, watcher poll/get/container endpoints, trigger exec/batch endpoints.
- **`dd:watcher-snapshot` SSE event**: full watcher + container inventory payload emitted immediately after `dd:ack` on SSE connect and after every poll cycle, so Drydock can prune stale containers.
- **OpenAPI 3.1 spec**: `api/openapi.yaml` documenting all endpoints, request/response schemas, and security schemes.
- **Security model doc**: `docs/security-model.md` describing the defense-in-depth posture.
- **Watchtower migration guide**: `docs/migrating-from-watchtower.md` for teams migrating from Watchtower.

### Fixed

- **Streaming through auth middleware**: response body flushing and WebSocket hijack now work correctly when wrapped by the auth middleware chain (`statusRecorder` forwards `Flush` and `Hijack`).
- **Version injection**: GoReleaser ldflags now correctly set `protocol.AgentVersion` at build time.

## [0.1.0] - 2025-06-01

### Added

- Initial release of Portwing remote Docker agent.
- **Transparent Docker API proxy**: forwards Docker API requests from the Drydock platform to the local Docker daemon in standard mode.
- **Edge mode**: WebSocket tunnel to Drydock platform (`DRYDOCK_URL` + `TOKEN`) for environments where inbound connections are not possible.
- **Drydock adapter**: full Drydock protocol compatibility — container sync, component sync, watcher/trigger stubs, SSE broadcasting.
- **SSE event stream**: real-time container state events at `/api/events`.
- **Standard mode HTTP server**: `/_portwing/health`, `/_portwing/info`, `/api/containers`, `/api/containers/{id}/logs`, `/api/events`.
- **Token authentication**: `TOKEN` environment variable with timing-safe comparison.
- **Rate limiting**: 10 failed auth attempts per IP per minute.
- **Multi-arch Docker image**: `linux/amd64` and `linux/arm64` via GoReleaser + Wolfi (Chainguard) base image.
- **Static binary**: CGO_ENABLED=0, stripped, no external runtime dependencies.
