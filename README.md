# Auto-deploy

Deploy to a server you cannot reach, using only the server's own outbound connection to GitHub.

**Status: design stage.** There is no tool to install yet. These notes describe a working deployer built for one
project, and what a version for everyone needs.

## The idea

Sometimes a server is up and serving, but you cannot get to it: SSH works only on one network, you are
travelling, and the firewall breaks Tailscale, Cloudflare Tunnel and similar tools. If the server can still
reach GitHub, it can deploy itself:

1. You push a **signed git tag** from anywhere.
2. A timer on the server notices the tag within 15 minutes.
3. The server checks that the tag is trusted, builds it, deploys it and checks its health.
4. The result comes back as a **GitHub issue**, so you can follow it from a phone.

Nothing ever connects in to the server. You need access once, to install it.

## Goals

- **One config file** holds every setting.
- **Simple to install:** download it, fill in the config, run one setup command.
- **Customisable:** each project brings its own build, deploy and health commands, and can change the rest.
- **Safe by default:** only a signed release can deploy, and a rollback stays rolled back.

## Documents

| Document | What it covers |
| --- | --- |
| [docs/CONTEXT.md](docs/CONTEXT.md) | The problem, how the original version works, and what real use has shown |
| [docs/COUPLING.md](docs/COUPLING.md) | What is generic, what was tied to the original project, and the contract between the parts |
| [docs/ROLLBACK.md](docs/ROLLBACK.md) | A rollback bug in the original design and how to avoid it |
| [docs/OPEN-SOURCE-PLAN.md](docs/OPEN-SOURCE-PLAN.md) | Requirements, other known problems, alternatives and open decisions |
