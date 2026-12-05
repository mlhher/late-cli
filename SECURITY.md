# Security Policy

## Supported versions

Only the latest release receives security fixes. Please update before reporting.

## Reporting a vulnerability

Please report vulnerabilities privately, not in public issues:

- **Preferred:** GitHub's private reporting, via the "Report a vulnerability" button in this repository's Security tab.
- **Alternatively:** email <contact@mlgpt.io>

Please include the affected version, steps to reproduce, and the impact. I aim to acknowledge reports within a few days and will credit reporters in the advisory unless you prefer otherwise.

## Out of scope

- **late-podman running a repository's devcontainer configuration.** Like `devcontainer up` or `docker compose up`, `late-podman` builds and runs the environment the repository describes, including `postCreateCommand`, mounts and Dockerfiles. Only use it in repositories you trust.
- **`--i-promise-i-have-backups-and-will-not-file-issues` / `--yolo`.** These flags intentionally disable approval prompts.
- **Folders you have explicitly trusted.** Trusting a folder ("Load and trust" or `--trust-folder`) allows its `.late` extensions to run.
