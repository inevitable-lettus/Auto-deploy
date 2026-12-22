# What is generic and what is not

Script names refer to the original deployer, which is not included in this repository.

## Reusable almost as it is

These parts of `vm-deployer.sh` do not depend on the project:

- the single-run lock, and recovery from a run that was killed;
- finding the newest tag with a cheap `ls-remote`;
- all the trust checks, and the off switch;
- failed, waiting and skipped states for a tag;
- GitHub issues for failures, the queue for unsent reports, closing old failures after a success;
- redacting log lines before they are sent;
- the heartbeat, status file and attempt history;
- the disk space check and self-update from a pinned copy (the self-update code is in `deploy-common.sh`).

`tag.sh` and `next-version.sh` are also close to generic.

## Tied to the original project

| What | Where | What a generic version needs |
| --- | --- | --- |
| Two images, `api` and `edge`, deployed in two phases | `vm-deployer.sh`, `build.sh` | A list of steps, with one build and one deploy as the default |
| The start check is a Node and tsx command that imports `src/main.ts` | `vm-deployer.sh` | An optional command supplied by the project |
| Health paths, ports and host names | `vm-deployer.sh` `healthy`, `deploy-common.sh` | Settings: one or more URLs |
| Restarting services named `api worker edge` | `vm-deployer.sh` `bring_up`, `deploy-common.sh` | An optional "start" command |
| Environments fixed to `dev` and `prod` | `lib.sh` `check_env` | A free name per installation |
| Version format `prod-YY.WW.a` | `lib.sh`, `tag_pattern` | A configurable pattern **and** a proper version sort (see below) |
| Default repository, image prefix and folder paths | `lib.sh`, `vm-deployer.sh` | Required settings with no project default |
| User name, folder and unit names fixed in the installer and units | `install-deployer.sh`, `systemd/` | Generated from settings. `DEPLOY_USER` changes the installer's user, but not the `User=` line in the unit |
| Interval written as 15 in the status file and issue text | `vm-deployer.sh` | One setting, shared with the timer |
| Checks for this app's secret files, networks and data sync | `deploy.sh`, `deploy-common.sh` | Nothing: this belongs to the project, not the tool |

**Version sorting.** Tags are compared as plain text with `sort`. That works only because every part has a fixed width.
With semantic versions, `v1.10.0` would sort before `v1.9.0`, and the deployer would ignore the newer release.

## The contract between the deployer and the project's deploy

Today this is implicit. A generic version should make it explicit and small.

**The deployer gives the deploy command:**

- the checkout, already on the tag, as the working directory;
- `IMAGE_TAG`, the environment name, `SKIP_PULL=1`, and `SKIP_SYNC=1` in phase B;
- `DEPLOY_LOCK_HELD=1`, because the deployer already holds the lock.

**The deployer expects back:**

- `<secrets>/deployed.tag` holds the tag that is running **now**. This decides success or failure. The exit code
  only adds a warning;
- the text `FAILED, rolling back` in the output if anything was stopped. Matching log text like this is fragile;
- after a failure, the previous release is running again;
- the images of the running release are kept, because phase A re-tags the running web image;
- saved copies of the compose files, used to start the release again after a crash.

**Possible generic form:** three commands supplied by the project (`build`, `deploy`, `health`) and two optional ones
(`smoke`, `start`). The tool, not the project, would record the running tag. Different exit codes would separate
"refused, nothing changed" from "failed, rolled back".

## Tools it needs

- **Server:** Linux with systemd, bash, git, curl, jq, perl, Docker with buildx, and `flock`. SSH tag signatures need
  git 2.34 or later. If `flock` is missing, it runs with no lock and no warning.
- **Your machine:** git, an SSH key set up for signing, and push access for tags.
- **GitHub:** a read-only way for the server to fetch the repository, and a separate fine-grained token that can only
  read and write issues.
- **Optional:** a heartbeat service, such as healthchecks.io.
