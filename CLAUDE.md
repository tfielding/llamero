# Notes for Claude

## Keep Llamero generic
- No code, prompts, defaults or docs that only suit one setup: nothing written for a particular
  MCP server (Frigate, Home Assistant, ...), camera, sensor or home.
- What's specific to a setup belongs in the user's `config.yml` and knowledge folder.
- If a problem shows up in one setup, fix the general cause, not that case.
- Products may be named as examples in the README and `config.example.yml`.

## No personal information, ever
- This repo is public. Nothing personal goes in code, comments, tests, docs, the changelog or
  commit messages: people's names, phone numbers, emails, addresses or locations, account or chat
  ids, device, host, node or camera names, real IP addresses, keys, tokens, photos.
- Don't paste real logs, alerts, messages or config. Rewrite them with made-up values.
- Use neutral placeholders: `+15550000001`, `192.168.1.50`, `front_door`, "Alex".
- Check the whole diff for this before showing it.

## Changes
- Don't commit or push. Show the diff; the owner commits.
- Run `make check` before calling a change done.
- Follow CONTRIBUTING.md: tests for new behaviour, a README row for a new setting, and a line under
  "Unreleased" in CHANGELOG.md for user-visible changes.
