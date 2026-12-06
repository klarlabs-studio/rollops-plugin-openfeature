# Rollops OpenFeature plugin

Use reviewed Rollops v1 deployments to control boolean flag exposure in
OpenFeature through flagd. The plugin checks the approved flag revision and
commits the new exposure and replay receipt in one SQLite transaction. flagd
polls a read-only HTTP endpoint for committed flag definitions.

## Set up the flag store and flagd

Use a private directory on a local filesystem. The Rollops plugin and the sync
server must be able to open the same database and its SQLite WAL and shared
memory files. Run both under the same dedicated account. The seed command
creates a new database with mode `0600`.

```sh
export OPENFEATURE_FLAGD_DB=/var/lib/rollops-openfeature/flags.db
rollops-plugin-openfeature seed --environment production --flag checkout --percentage 25
rollops-plugin-openfeature serve
```

Run flagd with this server as its HTTP sync source. The sync server listens on
loopback by default. For a remote flagd process, expose the source through an
authenticated reverse proxy and restrict its network access.

```sh
flagd start --uri http://127.0.0.1:8085/flags/production
```

Each environment has its own `/flags/<environment>` snapshot. The plugin
publishes fractional boolean targeting and preserves the flag's disabled state.
flagd polls and applies the committed snapshot on its configured polling
interval. [flagd HTTP sync configuration](https://flagd.dev/reference/sync-configuration/#http-configuration)

Use `seed` to create flags before handing control to Rollops. To migrate from
the pre-v1 HTTP writer, read each flag's current percentage and disabled state
from its existing source. Seed the same values into the database, add
`--disabled` where applicable, then point flagd at the new sync endpoint with
the old writer offline. A repeated seed fails if the flag already exists.

## Register the plugin in Rollops

Install the plugin binary and compute its SHA-256 with `shasum -a 256` or
`sha256sum`. Set `OPENFEATURE_FLAGD_DB` and grant the plugin access to that
variable in `ROLLOPS_PLUGIN_ALLOWED_ENV` wherever the Rollops daemon or local
CLI runs. If the plugin host restricts file access, allow the database and its
`-wal` and `-shm` companions.

Register `checkout-prod` in `ROLLOPS_FLAG_PROVIDERS` with the absolute binary
path, its SHA-256, the catalog environment ID, deployment target reference,
flag key `checkout`, and provider environment `production`. Reference
`checkout-prod` in the deployment's reviewed feature-flag binding. See the
[Rollops v1 reviewed feature flag guide](https://github.com/klarlabs-studio/rollops/blob/main/docs/api-v1.md#reviewed-feature-flags).

## Development

Run `make test` for the Rollops reviewed-provider conformance suite and the
flagd sync tests. Run `make build` to build the plugin and `make checksum`
to compute the binary digest for registration.
