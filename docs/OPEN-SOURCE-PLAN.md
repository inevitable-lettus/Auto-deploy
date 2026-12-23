# Planning the open source version

This is the plan from before the tool was built, kept for its reasons. [CONFIG.md](CONFIG.md) describes the tool itself.
It was written in Go, not bash, because it needs layered settings and real version numbers.

## Requirements

- A separate tool with new files, not a copy of the original deployer.
- One config file.
- Simple download and setup.
- As customisable as possible, without making the simple case harder.
- A rollback must stay rolled back.

## Problems in the original version to avoid

1. **A hand rollback is undone.** See [ROLLBACK.md](ROLLBACK.md). The new tool must not inherit this.
2. **Only the newest tag is considered.** If the newest tag is refused, failed or skipped, an older good tag that was
   never deployed is not tried. Anyone who can push tags can also block releases this way, without a signing key.
3. **Log lines are sent to GitHub issues.** Redaction catches common patterns such as `PASSWORD=...`, not every secret. If
   the repository is public, those issues are public. A generic version should send no log lines by default, or
   report to a separate private repository.
4. **There is no remote rollback.** The only way back is a new tag that reverts the change. Database migrations are
   never undone.
5. **Secrets and server settings cannot be changed remotely.** A release that needs a new secret still needs access.
6. **The signing key list can go stale.** It is changed by hand on the server, so a lost or replaced key needs a visit
   (or a release signed with the old key). List a second key at install.
7. **An expired issue token is noticed late.** Deploys continue and success records silently stop. The heartbeat turns
   to failure only once a failure report cannot be sent.

## Alternatives people will ask about

From general knowledge, not researched yet. Check these before writing the public README.

| Tool | Works without inbound access? | Difference |
| --- | --- | --- |
| GitHub Actions self-hosted runner | Yes, it polls GitHub | **The closest alternative.** Free to use as of December 2026. It runs whatever a workflow says and depends on Actions. It has no signed-release check of its own |
| `ansible-pull` with a timer | Yes | Pulls and runs a playbook. Trust checks, reports and recovery are up to you |
| Watchtower and similar | Yes | Follows new container images. Does not know about migrations, signed releases or your deploy script |
| Flux, Argo CD | Yes, they pull | Built for Kubernetes |
| Webhook receivers, SSH-based tools | No | They need a way in |

So "pulls from GitHub" is not new on its own. What this can offer is a small tool for **one server** that combines:
signed release tags checked on the server, failure reports you can act on from a phone, recovery without access, and no
dependency on GitHub Actions. The README should explain when a self-hosted runner is the better choice.

## Ideas, not decisions

- **First version:** one server, one app, GitHub, systemd, and the project's own `build`, `deploy` and `health` commands.
  Docker should be the example, not a requirement.
- **Keep it in bash at first.** The current code is tested and has no runtime to install. Reconsider if
  configuration or version sorting becomes awkward.
- **Keep the safe defaults:** signed tags required, opt-in per release, failed tags never retried.
- **Reuse the test approach:** a scratch git remote and fake commands, no network or Docker.
- **Prove it on a second, unrelated project** before calling it generic.
- **Later, if asked for:** several apps per server, GitLab, a signed rollback tag, prebuilt images from a registry.

## Decisions for the owner

1. **Name.** "Auto-deploy" is hard to search for.
2. **Licence.** MIT and Apache-2.0 are the usual choices. Without a licence, nobody else may legally reuse the code.
3. **Docker required or optional.**
4. **How much the tool owns:** only "notice, verify, run, report", or also rollback and restart.

## Before the first release

- Choose a licence.
- Add a security policy. This tool runs code on production servers, so people need a private way to report problems.
