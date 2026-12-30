# North Star

Help operators tell whether a scheduled job reported success on time.
For active checks, judge the outcome by the [ping contract](docs/reference.md#ping-api)
and the configured deadline. Activity alone cannot establish success.
Keep the verdict independent of dashboard refreshes and webhook delivery.

## Design principles

- Keep the service small and easy to self-host.
- Keep job execution independent of ping delivery. Preserve the job's
  exit status and report unconfirmed delivery separately. If reporting
  fails, retry only the ping. Acknowledge a ping only after its effect
  on monitoring state is durable.
- Support GitOps by keeping check configuration declarative in YAML.
  Job authors must define each check explicitly. CI may only validate
  and combine those definitions. Never infer checks from CronJob labels
  or schedules.
- On startup, apply the declared configuration and restore monitoring
  state from PostgreSQL. Restarts and redeployments alone must not
  clear outages, reset deadlines or discard pending alerts.
- Keep the dashboard minimal and read-only.
- Prefer simple solutions with few dependencies and low operational overhead.
