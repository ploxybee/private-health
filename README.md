# Private Health

A personal health hub for collecting and exploring health and environmental data. The first version will import data from a Fitbit Air through the Google Health API and present historical charts and simple trends in a private web interface.

This repository currently contains an initial plan, not a working application.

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

## Daily sleep duration

After fetching the sample data, run `go run ./cmd/sleep-duration` to display daily sleep duration from `private/health-data.json`. Use `-input path/to/export.json` to read a different health-fetch export. The command sums the reported minutes asleep across all sessions, including naps, by each session's local end date. Dates without sleep sessions are shown as `no data`; they are not assumed to have zero sleep. The output contains personal health information.
