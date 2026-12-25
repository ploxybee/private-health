# Google Health API: readiness and sleep research

Research for the mobile health dashboard decision map. Checked 25 December 2026 against Google's published documentation and this repository; no live account data was accessed.

## Scores and inputs

Google's [complete data type catalog](https://developers.google.com/health/data-types) does not list a readiness score or sleep score. Its [v4 data-point schema](https://developers.google.com/health/reference/rest/v4/users.dataTypes.dataPoints) documents sleep and its summaries without either score. This is a documentation finding, not proof that Google has no internal or future endpoint. Treat any independent readiness or sleep score as a new app-specific calculation, not Google's score; whether to calculate either remains a product decision.

The API lists `daily-heart-rate-variability` and `daily-resting-heart-rate`, readable with `googlehealth.health_metrics_and_measurements.readonly`. Fitbit Air is listed as compatible for both and for `sleep`, which uses `googlehealth.sleep.readonly`. These are device capabilities, not a guarantee that this account has data. See the [data type catalog](https://developers.google.com/health/data-types) and [device compatibility](https://developers.google.com/health/data-types/device-compatibility).

Google's [sleep guide](https://developers.google.com/health/data-types/sleep) says the daily HRV value for Fitbit/Pixel is the median RMSSD of valid five-minute windows from the main sleep, despite the field's `averageHeartRateVariabilityMilliseconds` name. Partner-sourced daily values may be simple averages. A Fitbit/Pixel session must last at least three hours and have stages for the five-minute HRV samples; rejected windows lead to gaps. Daily sleep-derived metrics generally require three-hour sessions, and daily HRV refers to the main sleep, whereas this repository defines daily sleep duration across all sessions, including naps. These semantics matter for baseline and readiness decisions; missing readings are not zero.

## Sleep detail

The [sleep schema](https://developers.google.com/health/reference/rest/v4/users.dataTypes.dataPoints) includes session start/end and offsets; sleep type; stage intervals; short awakenings; out-of-bed intervals; processed, nap, main-sleep and stage-status metadata; and summary totals for stages, asleep, awake and sleep period. Classic sessions use awake/restless/asleep, while staged sessions can use awake/light/deep/REM. Short awakenings can overlap stages, so they must not be summed as separate stage durations. A processing or missing stage status should be represented honestly, not fabricated. [Sleep guide](https://developers.google.com/health/data-types/sleep).

The guide documents sleep efficiency as asleep divided by time in bed, rounded to a percentage, but says the efficiency computation precedes final stage processing, so recomputation from returned final fields need not match Google's displayed score. Sleep onset latency defaults to zero for automatically detected logs and is populated meaningfully for explicitly logged or edited in-bed times. Neither fact establishes that the sleep score in the screenshot is available. [Sleep guide](https://developers.google.com/health/data-types/sleep).

For history, Google recommends `reconcile` to deduplicate overlapping sources, filters by session end (physical or civil), and paginates sleep with a maximum page size of 25. Google recommends reading the entire available history under granted scopes, but the actual history, stages and grant are account/device dependent. [Sleep guide](https://developers.google.com/health/data-types/sleep); [developer checklist](https://developers.google.com/health/developer-checklist); [data management](https://developers.google.com/health/data-management).

## Existing repository

The existing dashboard already synchronizes reconciled sleep, daily HRV and daily resting heart rate, with the relevant read scopes, backfill and per-metric status (see `README.md`, `cmd/health-dashboard/sync.go`, and `cmd/health-dashboard/metric_sync.go`). Sleep import decodes end time, offset and minutes asleep into columns but also stores the full returned sleep object as `source_json` in `sleep_sessions`; this may make richer details available for already imported sessions if present in responses. It has not been checked against the user's database, and previously captured data cannot be assumed to include any particular optional fields (`cmd/health-dashboard/main.go`, `cmd/health-dashboard/sync.go`).

## Remaining verification and decision inputs

- A consented live-account check is required to establish whether this user's actual sessions include stage data, short awakenings, main-sleep flags and enough HRV/RHR history; do not put personal measurements or raw records in issues or logs.
- Choose whether and how to calculate independent readiness; define baseline, data sufficiency, historical behavior and explanation with the user. Nothing in the API findings validates a particular formula.
- Decide whether to expose a sleep score at all, how to describe any derived efficiency, and how main sleep, naps, partial processing and missing stages appear.
