Docker stays the default engine. Station stays experimental.

## Before you update

- **Save a copy of the data directory.** This release changes the database, and older releases refuse to open it afterwards.
- **Back up the new `relay-secret.key`** in the data directory, unless you set `RELAY_SECRET_KEY` yourself. Stored secrets cannot be recovered without it.
- **Daily database backups start on their own.** They use disk space in `backups/`. Set `RELAY_BACKUP_INTERVAL_HOURS=0` to turn them off.

## New

- A new dashboard. Every page has its own address, the chosen project and lane are kept across refreshes and sessions, and it loads faster. All settings of the old dashboard are still there, some in a different place.
- Preview lanes can be given more time from the dashboard.
- PostgreSQL backups: daily, or with `relay db backup`. Also `relay db backups`, `restore`, `download` and `delete-backup`.
- `relay logs` without an ID follows the running app.
- Slack and Discord receive readable deploy messages. Failed deliveries are repeated, and JSON notifications are signed.
- Owners can export app secrets as a `.env` file under **Server -> Security**. Pasted `.env` text may now contain quoted values with several lines, such as private keys.
- A beta channel: `relay agent install --beta` and `npm install -g @relay-org/relay@beta`.

## Fixed

- Station: images that run as a user other than root, such as unprivileged nginx, exited right after the start. They could not open their own output, and their files and `/tmp` had lost their owner and permissions. Deploy such apps again to rebuild the image.
- Station: the lines of a heredoc in a Dockerfile (`RUN cat > file <<'EOF'`) were left out without a warning. They now work in `RUN`. `COPY` and `ADD` with a heredoc stop the build with an error.
- Station: lanes with session routing answered 502 while relayd was down or restarting. Affects v0.1.148 and v0.1.149.
- Several dashboards loading at the same time could use up all database connections and hang the server.
- The browser security policy blocked the form that creates a GitHub App.
- RelayDB did not start with its default connection pooler: the pooler rejected its configuration, and could not log in to PostgreSQL 14 or later.

## Security

- Secrets are always encrypted. Relay generates a key if none is set, and encrypts values that were stored as plain text, including git tokens.
- A key saved in the dashboard moves out of `relay.db`, the file it protects.
- With a missing or wrong key, deploys and starts stop with an error. Before, apps received unreadable values.
