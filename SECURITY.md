# Security

## Report a problem

Please use [a private report](https://github.com/inevitable-lettus/auto-deploy/security/advisories/new), not a public issue.

## What protects your server

- **Signatures.** A release's code runs on your server with your live settings. Only tags signed by an SSH key in
  `/etc/deployer/allowed_signers` are accepted. Someone who can push to the repository, or who takes over your GitHub
  account, still cannot deploy without a key.
- **The name inside the signature** must match the tag, so an old signed tag cannot come back under a higher number.
- **The branch and the history.** The commit must be on your branch and must contain the running version.
- **Settings on the server.** They belong to root. The tool refuses them if another user could change them.

## What does not

- **A signed release is trusted completely.** It runs as the `deployer` user, so it can read the secrets and change the
  records of that user. If `deployer` is in the `docker` group, it can become root. Protect your signing key, and review
  what you sign.
- **Turning off `trust.signed_tags`** means that everyone who can push can run code on the server.
- **The candidate** is only as separate as you make it. The tool gives it another port and other settings. It cannot
  tell whether those point to your live database.
- **Logs** can contain anything that your commands print. They stay on the server.

Use separate tokens: one that can only read the code, and one that can only write issues.
