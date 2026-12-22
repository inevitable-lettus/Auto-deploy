# Context: where this comes from and how it works

Script names refer to the original deployer, which is not included in this repository.

## The problem

The original version was built for a website on a server whose SSH was open only to its own local network. The network's
firewall also intercepted the TLS connection Tailscale needs, so the usual ways around that did not work. The
maintainer was about to travel, and GitHub Actions was not available to the project.

One thing did work: the server could reach GitHub. So the direction was reversed. Instead of someone pushing a
release to the server, the server pulls it.

## When this approach fits

All of these need to be true:

- the server has outbound HTTPS or SSH to GitHub;
- you can get on the server **once**, with sudo, to install it;
- the server can build the release itself, or fetch it from somewhere it can reach;
- you are allowed to run it there. It opens no inbound path, but it does let a git tag change a server
  that others may be responsible for, so the server's owner should know.

If inbound SSH or a tunnel works, those are simpler.

## One run, step by step

A systemd timer starts `vm-deployer.sh` 15 minutes after the previous run ended.

1. **Lock.** Takes the same lock as a hand-run deploy or rollback. If it is busy, the run exits.
2. **Tidy up.** Removes stale git lock files, and sends any reports that could not be sent earlier.
3. **Is the site up?** Asks the site and API on the loopback address. If they do not answer, it starts the running
   release again and reports that.
4. **Was the last run cut short?** If so, it reports it and marks that tag as failed.
5. **Anything new?** `git ls-remote` for the newest release tag. Usually there is nothing and the run ends here.
6. **Trust checks** (next section).
7. **Disk space**, then **checkout** of the tag. It refuses if someone changed files on the server.
8. **Build the API image** and start it once, with no network, to catch an image that builds but cannot start.
9. **Deploy phase A:** the new API with the old web image. This includes the database migration and the checks.
10. **Build the web image** against the API that is now live, then **deploy phase B**.
11. **Report** as a GitHub issue, and ping a heartbeat URL.

The two phases exist because this project's web pages are pre-rendered from the live API. Most projects will need
only one build and one deploy.

## Trust checks

The tag's code runs on the server with Docker access and the production secrets. These checks are therefore the
whole security boundary. A tag is deployed only if:

| Check | What it stops |
| --- | --- |
| It is the newest release tag, and newer than the running one | Replaying an old release |
| It is annotated and says `auto-deploy: yes` | Deploying a tag meant for a hand deploy |
| Its signature matches a key listed on the server, outside the repository | Anyone who can push tags but does not hold the key |
| The name inside the signed tag matches the tag's name | Re-publishing an old signed tag under a newer name |
| Its commit is on the release branch | Releasing code that was not merged |
| The running commit is its ancestor | Downgrades and side branches |
| The release branch has no `auto-deploy.off` file | Deploying while the switch is off |

The deployer runs from its own pinned copy, not from the checkout it deploys. After a successful deploy it
moves that copy to the new release, if the new script passes a self-check. That is how it can be fixed without
visiting the server.

## When something goes wrong

- **The tag is bad** (trust, build, start check, deploy): the tag is marked failed and never retried by itself. An
  issue says what stage failed, whether production changed, the last 80 log lines and what to do next. The fix is a
  new tag.
- **The tag could not be tried** (GitHub unreachable during the fetch, low disk): reported once, then retried on every
  run.
- **The deploy failed part-way:** `deploy.sh` puts the previous release back. Migrations are not undone.
- **GitHub cannot be reached to report:** the report is kept and sent later.
- **The deployer itself died:** the heartbeat service notices the missing ping and sends an email.

The outcome of a deploy is read from the recorded running version, not from the exit code, because the project's
`deploy.sh` also returns an error when the release is live but a later data sync failed.

## What real use has shown

- A deliberately bad tag was refused and opened an issue, which proved the alert path.
- Three real releases then deployed automatically, two of them without any access to the server. One was timed: about
  8 minutes from tag to finished deploy.
- Failures beyond the refused tag are covered by tests with fake Docker and deploy commands, not yet by real incidents.

Lessons that shaped the current version:

- **An image can build, pass its tests and still fail to start.** That happened in a release before the deployer
  existed, so it starts the new image once before stopping anything.
- **Anything that needs a person on the server will eventually block you.** Self-update, automatic restart, stale-lock
  removal and image clean-up were all added right after the first install for this reason.
- **Do not mark a tag failed for a network or disk problem.** Only a new tag could then fix it.
- **Test the alert before relying on it.** Do it with a bad tag while you still have access.
- **Nothing shows on GitHub while a run is in progress.** The status file was extended to show the current stage.
- **An unfamiliar setting must not stop the deployer.** It warns and carries on.
