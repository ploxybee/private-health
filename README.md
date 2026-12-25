# Private Health

A personal health hub for collecting and exploring health and environmental data. The first version will import data from a Fitbit Air through the Google Health API and present historical charts and simple trends in a private web interface.

The local dashboard displays and synchronizes sleep, steps, resting heart rate, and heart rate variability from Google Health. It also works with locally imported data while offline.

## First version

- Import available sleep duration, resting heart rate, heart rate variability (HRV), and daily steps from Google Health.
- Backfill as much history as the API and granted permissions allow, then sync approximately once a day.
- Store imported data in SQLite on the server and show the time of the last successful sync and any sync failures.
- Display historical charts and simple trends in a web interface that works across personal devices.
- Run on a Hetzner server using Docker Compose, with access restricted to the owner's devices via Tailscale.
- Document and verify a backup and restore procedure for the database.

## Planned architecture

```mermaid
flowchart LR
    Fitbit[Fitbit Air] --> Phone[Google Health app]
    Phone --> Google[Google Health]
    Google --> API[Google Health API]

    subgraph Server[Hetzner server]
        App[Go application<br/>sync, analysis and web interface]
        DB[(SQLite database)]
        Backup[Database backups]
        App <--> DB
        DB -. backup and restore .-> Backup
    end

    App -->|OAuth and data requests| API
    API -->|Health data| App
    Devices[Personal devices] -->|Tailscale private network| App
```

The Go application is planned as a single deployable service that serves the web interface, handles Google authorization and scheduled imports, and calculates the initial trends. SQLite provides local persistence. A separate frontend framework or additional services can be introduced if the project's needs justify them.

## Delivery plan

1. **Validate access:** Set up a Google Cloud project and OAuth client; verify Google Health API access, permissions, supported data, historical limits, and the authorization flow for this personal deployment.
2. **Import and store:** Connect the personal Google Health account, backfill available records, and implement repeatable daily sync with visible status and failures.
3. **Explore:** Build a responsive dashboard for the four initial metrics, with historical charts and simple trends. Represent missing data clearly.
4. **Deploy and recover:** Package with Docker Compose, restrict access using Tailscale, and document and test database backup and restore.
5. **Expand later:** Add other health data and environmental sources, such as room temperature and CO₂, when there is a concrete use for them.

## Privacy and access

This is intended for one person. The dashboard should only be reachable over the owner's private network, and Google access should request only the permissions needed for the chosen metrics. Health data and authorization credentials must be protected on the server and kept out of the repository and logs. Backups should receive the same care as the live data.

Google OAuth is used to authorize data access; it is distinct from controlling access to the dashboard. The exact OAuth callback and credential storage approach will be settled during implementation. Google notes that authorizations in testing mode can expire, so the integration should make reauthorization visible when needed.

## Open implementation checks

- Confirm the API's currently available records, historical access, scopes, and practical refresh limits for each selected metric.
- Confirm the OAuth setup and callback requirements for a private, single-user application, including any testing-mode restrictions or verification requirements.
- Decide how to handle updated, missing, or duplicate records and preserve enough source information for future integrations.
- Choose the charting approach and define the initial trend calculations after inspecting the available data.
- Define backup storage, retention, and a restore test appropriate for the server.

## References

- [Google Health API overview](https://developers.google.com/health/about)
- [Google Health API device compatibility](https://developers.google.com/health/data-types/device-compatibility)
- [Google Health API data access and authorization](https://developers.google.com/health/migration/data-access)
- [Domain glossary](GLOSSARY.md)

## One-time Google Health retrieval

This local command retrieves the last 30 calendar days (including today) of reconciled sleep sessions, step intervals, daily resting heart rate, and daily HRV. It saves the complete API response pages as JSON; steps are intervals, not yet daily totals. Daily dates and civil-time filters use the computer's local timezone. Results depend on device support, account permissions and available data.

1. In Google Cloud, enable the Google Health API. Under Google Auth Platform, set the audience to External and Testing and add the personal Google Account linked to your Google Health profile as a test user.
2. In Data Access, add these read-only scopes:
   - `https://www.googleapis.com/auth/googlehealth.activity_and_fitness.readonly`
   - `https://www.googleapis.com/auth/googlehealth.health_metrics_and_measurements.readonly`
   - `https://www.googleapis.com/auth/googlehealth.sleep.readonly`
3. Create a Web application OAuth client with the exact redirect URI `https://localhost:8080/oauth/callback`. Download its JSON and save it as `private/client_secret.json`. Do not share or commit it. If you change the redirect URI later, download the JSON again.
4. Install [mkcert](https://github.com/FiloSottile/mkcert) and run the following locally. `mkcert -install` adds a local certificate authority to your system/browser trust stores and may request your system password. Protect its private root key; see the mkcert documentation.

   ```sh
   mkdir -p private
   chmod 700 private
   mkcert -install
   mkcert -cert-file private/localhost.pem -key-file private/localhost-key.pem localhost
   chmod 600 private/localhost-key.pem private/client_secret.json
   ```

5. Run `go run ./cmd/health-fetch`, open the displayed URL in your normal browser on the same computer, and grant the three read permissions. The callback listens only on localhost. The command checks that the Google account is linked to Google Health and writes `private/health-data.json` with owner-only permissions. It will not overwrite an existing file; move or delete that file before another run. OAuth tokens are held only in memory and a new authorization is needed each run.

The `private/` directory is Git-ignored. Keep its contents and your health data private, including backups. To choose other file paths, see `go run ./cmd/health-fetch -h`; ensure those paths are protected and excluded from Git. A denied permission or failed API request stops the retrieval without saving a partial output. No data is imported until the account owner completes Google consent.

Both commands write structured logs by level to `log/` when started from the repository root. Use `-log-dir` to choose a different directory. Logs contain request metadata but omit request and response bodies, query values, credentials, and health data. If a log file cannot be used, the command reports the problem on stderr and continues.

## Local sleep dashboard

After creating the local certificate as described above, run `go run ./cmd/health-dashboard` and open [https://localhost:8443](https://localhost:8443). The dashboard listens only on localhost and requires no separate login. A sample is optional.

If available, the application imports sleep sessions from `private/health-data.json` into `private/health.db` once. Later starts use the database even if the sample is unavailable. Both files contain personal health information and are excluded from Git. The chart includes naps by each session's local end date, uses green for at least 7 hours, yellow for more than 6 but less than 7 hours, and red for 6 hours or less, marks incomplete days and today, and offers date ranges and an optional seven-day average. Hover over the chart to see each day's reading, or focus it and use the arrow keys. Select Custom dates to choose an inclusive start and end date (up to 100 years). No Google connection is needed to view imported data.

Use `go run ./cmd/health-dashboard -h` to configure paths or the HTTPS port. Keep custom paths private and out of version control.

### Connect and sync health metrics

Use the Google Cloud External / Testing setup, OAuth web client, and locally trusted certificate described above. The client must include `https://localhost:8080/oauth/callback`, and the account must be linked to Google Health. Run the dashboard, select **Connect or reconnect**, then approve the read-only sleep, activity, and health-metrics permissions in your browser. If you previously connected sleep, reconnect to grant the additional permissions. After the callback confirms the connection, return to the dashboard. The dashboard stores the refresh token in `private/refresh-token.json` with owner-only permissions; keep this file private and out of version control.

The dashboard syncs the latest seven days on startup, roughly daily while running, and when you select **Sync now**. Each metric updates independently after all pages for that metric have been fetched. A failure leaves its saved values in place and does not prevent other metrics from updating. The dashboard shows per-metric errors, history progress, and the last successful recent sync. A previously saved value is retained if Google no longer returns it; a later returned value replaces it, including a recorded zero.

Older available history is fetched in the background, with checkpoints for restart and retry. Approximately weekly, the dashboard checks older history again; if it was stopped, it resumes when next started. Finding the first step date requires scanning Google's raw step intervals, including zero-only intervals; only the earliest date and progress are stored. Daily totals, not the raw intervals, are saved. Google API limits, permissions, or errors can prevent completion; check each metric's history status.

Google Testing-mode refresh tokens can expire after seven days. Tokens can also be revoked or expire for other reasons. When the dashboard asks you to reconnect, repeat the authorization flow; refreshing an access token does not extend that seven-day limit.

### Manual live check

With your own authorized Google Health account, connect in the dashboard and confirm that all four metrics and their sync status appear. Compare a few daily step totals, including any zero and missing days, with the Google Health app; check the first available dates and the history status. Restart the dashboard and confirm it syncs without asking for consent again. If a permission is missing, confirm that its failure is visible and other granted metrics remain available. The sleep reconnect and revocation flow can be checked by revoking access in your Google Account, selecting **Sync now**, and reconnecting. This check contacts Google and uses your personal health data; automated tests use synthetic data and a controlled HTTP double instead.

### Daily step totals

The existing sample contains overlapping step intervals. Fetch Google's reconciled daily totals for the same dates with the one-time browser authorization flow:

```sh
go run ./cmd/health-fetch -daily-steps-from private/health-data.json -output private/step-rollups.json
```

Restart the dashboard to import the rollups. Keep both sample files private. The dashboard imports heart metrics from the original sample, preserves previously imported sleep, and works offline after import. If the step rollups are not yet available, the other charts remain usable. Once authorized, the dashboard synchronizes the metrics independently of this one-time fetch.

## Hosting on Hermes

The hosted dashboard runs in Docker Compose with an Asia/Singapore time zone.
Only the host's loopback port 18443 is published; Tailscale Serve supplies HTTPS
and limits access to the tailnet. The HTTPS origin is configured explicitly;
the OAuth client must include that origin followed by `/oauth/callback` as an
exact authorized redirect URI, and the downloaded client JSON must be updated.
Tailscale HTTPS publishes the machine and tailnet DNS names in certificate
transparency logs. Google Testing-mode authorizations may need reconnecting
weekly. Keep both the server and client devices connected to Tailscale.

The server checkout is `/home/hermes/private-health`; persistent private files
are in `/home/hermes/private-health-data`, outside Git. Set up that directory
with mode 0700 and its `deploy.env` file with mode 0600, owned by the account
that runs deployments. Its contents are:

```sh
HEALTH_DATA_DIR=/home/hermes/private-health-data
HEALTH_HOSTED_URL=https://YOUR-TAILSCALE-HOSTNAME.ts.net
```

Place `health.db`, `client_secret.json`, and `refresh-token.json` in that
folder with owner-only permissions. Optional initial import files are
`health-data.json` and `step-rollups.json`. The container runs as UID 1000 and
must have access to this directory. Keep OAuth credentials, the database, logs,
and backups private. The Hermes user needs Docker access to run deployments;
Docker access gives root-equivalent control of the host.

From a clean `main` checkout, commit and push changes first. Run `make deploy`
from your laptop; on Hermes run `make deploy-server`. Both fetch and fast-forward
`main`, build the image, back up the current database, and restart the service.
The server checkout must be clean. Override `HERMES_SSH`, `HERMES_SSH_KEY`, or
`HERMES_CHECKOUT` on the local make command if needed. Docker access and GitHub
read access must be configured for the Hermes account. Check `docker compose ps`
and the files in `/home/hermes/private-health-data/log` when debugging.

Run `make backup` on Hermes to make a SQLite-consistent, integrity-checked daily
snapshot under `private-health-data/backups`. Install the supplied daily scheduler as the Hermes user:

```sh
mkdir -p ~/.config/systemd/user
cp deploy/systemd/private-health-backup.{service,timer} ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now private-health-backup.timer
```

The latest seven dated snapshots are retained. To
restore, stop the dashboard with `docker compose down`, preserve the current
`health.db` and any SQLite sidecar files, copy the desired backup to `health.db`
with owner-only permissions, then run `docker compose up -d`. Verify the data
in the dashboard. These backups are on the same server and cannot recover from
loss of that server; copy them securely to another device until off-server
backups are configured. Do not copy a live SQLite database without the SQLite
backup command.
