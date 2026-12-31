# Security

Report vulnerabilities privately through the repository's **Security** tab, **Report a vulnerability**. Do
not open a public issue with details. Only the latest release is supported.

## How to report a vulnerability

Use GitHub's private reporting: the **Security** tab in the repository, then **Report a vulnerability**. Only
the project maintainer sees the report.

If you do not see the button, open an ordinary issue **without any details** and ask for a private channel.
Do not describe the vulnerability publicly until it is fixed.

A report should contain:

- the version (`./hub status`), the system and the Docker version,
- what the attacker needs (access from the internet, the home network, an account in the Hub, a third-party
  MCP server),
- steps to reproduce and the impact.

Do not send real tokens, passwords, backups or the content of records. Test only on your own installation,
preferably on the demo (`./hub install --demo`).

## Supported versions

Fixes are released only in a new release. The **latest release** is supported; fixes are not backported to
older ones.

## In scope

- bypassing sign-in, roles or the separation of private records, including disclosing that they exist,
- access to administration or another private interface from the internet,
- deploying a change to Home Assistant or placing an order without a person's confirmation,
- leaking tokens and passwords into a log, the audit, a page or process arguments,
- escape from a local application's container to data, Docker or a network that was not allowed,
- accepting an unsigned or older update,
- a bug in the installation and restore scripts that loses data or weakens protection.

## Out of scope

- the administrator of the computer running the Hub can read the database and the backups; this is a
  documented property,
- backups are encrypted but not signed; this is a documented limitation,
- what a third-party MCP server or application that you added and approved yourself does inside,
- the behaviour of AI clients, Home Assistant, Cloudflare, Docker and other third-party services and
  libraries (report it to their authors; but do write if the Hub uses a vulnerable version),
- a finding from an automated tool with no described impact,
- flooding the service from the home network.

## What to expect

The maintainer reads the report and replies in that private thread. The project promises no response or fix
deadlines and has no bounty programme. After a fix is released we will agree on disclosure and on whether to
credit you.
