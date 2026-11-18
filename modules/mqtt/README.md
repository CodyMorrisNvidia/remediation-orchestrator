# MQTT Module

Use `mqtt.on_topic(topic)` to wait for MQTT messages in `patterns.select()`, or
`mqtt.on_machine_state` to start workflows for validated machine-state failure
incidents. One background collector per tenant owns the broker connection.
Creating a module or an `on_topic` event source does not connect. Activating a
different tenant config version ends an unpinned collector on its next
discovery pass; the next activity loads that version. A pinned collector keeps
its selected config version.

The connection and waiters stay separate for each tenant:

```mermaid
flowchart LR
  accTitle: One collector and broker connection per tenant
  B["MQTT broker"]
  subgraph T1["Tenant A"]
    C1["Collector activity A"] -->|reads| S1[("Tenant A waiters")]
  end
  subgraph T2["Tenant B"]
    C2["Collector activity B"] -->|reads| S2[("Tenant B waiters")]
  end
  B <-->|"tenant A client ID"| C1
  B <-->|"tenant B client ID"| C2
```

The broker is illustrative; tenants can configure different brokers. Both
waiter sets are tenant-scoped rows in signalstore, not separate stores.

## Using `on_topic`

Inside a registered workflow, wait for a message with:

```python
payload = patterns.select("mqtt single", {
    mqtt.on_topic("sensors/temp"): lambda p: p.value,
})
```

`p.value` is the received payload string. The topic can be an MQTT filter,
including `+` and `#` wildcards. Consuming this source registers a waiter;
the collector subscribes on a later discovery pass, nominally every two
seconds. Messages before that subscription may be missed. This wait does not
fail immediately when the broker is unavailable or rejects a filter. Invalid
filters are logged and skipped without stopping healthy subscriptions; use a
workflow timeout when a bounded wait is required.

## Requirements

The `signalstore` module must be configured. MQTT uses signalstore rows as the
durable mapping between MQTT topics and Temporal signal channels.

The tenant-creation API accepts MQTT settings in JSON or TOML. Include both
`mqtt` and `signalstore` in the request. The onboarding wizard does not yet have
an MQTT settings form.

For example, with `MAESTRO_ENABLE_ONBOARDING_UI=true`, create a tenant using
TOML module settings. Set `MAESTRO_URL` to the server URL and `TOKEN` to an access
token with `site:admin` permission:

```bash
curl -X POST "$MAESTRO_URL/api/v1/tenant" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  --data-binary @- <<'JSON'
{
  "id": "tenant-mqtt",
  "display_name": "MQTT Tenant",
  "cluster_name": "mqtt-cluster",
  "module_configs_toml": "[signalstore]\n[mqtt]\nbroker_url = \"tcp://localhost:1883\"\nauth_method = \"none\"\n"
}
JSON
```

Module tables are top-level (`[signalstore]` and `[mqtt]`) in this request.
When MQTT connects, an omitted or empty `mqtt_client_id` becomes
`maestro-mqtt-<tenant UUID>`. This ID stays the same after restart because the
tenant's UUID stays the same. It is computed when connecting and is not written
into the saved configuration. The default tenant retains `maestro-mqtt`.
An explicit `mqtt_client_id` is used exactly as configured. Choose distinct
explicit IDs for tenants sharing a broker.

## Local Development

Start the optional Mosquitto broker profile with the usual local dependencies:

```bash
docker compose -f ./docker-compose.yml --profile mqtt up
```

Use this local config shape:

```toml
[modules.signalstore]

[modules.mqtt]
broker_url = "tcp://localhost:1883"
mqtt_client_id = "maestro-local"
auth_method = "none"
```

## Event Bus Auth

For internal Event Bus endpoints that require OAuth2, keep auth explicit:

```toml
[modules.mqtt]
broker_url = "tcp://event-bus.example.svc.cluster.local:1883"
mqtt_client_id = "maestro-event-bus"
auth_method = "oauth2"
ssa_token_url = "https://ssa.example/token"
client_id = "{env:MQTT_SSA_CLIENT_ID}"
client_secret_path = "/etc/maestro/event-bus/client-secret"
scope = "mqtt"
```

If the broker is exposed with `ssl://` or `tls://`, also configure
`root_ca_path`.

## Delivery and sessions

Consuming `on_topic` registers a waiter in signalstore; constructing the event
source does not. Two workflows waiting on the same filter share one broker
subscription. The collector discovers filters and reads current waiters again
for each message:

```mermaid
sequenceDiagram
  accTitle: MQTT delivery to workflows waiting on on_topic
  participant A1 as Workflow A1
  participant A2 as Workflow A2
  participant S as Signalstore
  participant C as Collector activity
  participant B as MQTT broker

  A1->>S: register sensors/temp waiter
  A2->>S: register sensors/temp waiter
  Note over S: holds waiters, not messages

  loop discovery, nominally every 2 s
    C->>S: read waiters
    S-->>C: wanted filters
    C->>B: SUBSCRIBE ungranted filters
  end

  B->>C: sensors/temp message
  C->>S: read waiters for this message
  S-->>C: A1 and A2
  C->>A1: signal with payload
  C->>A2: signal with payload
  C->>B: ACK after recipient attempts
```

This shows a successful `on_topic` delivery. The broker ACK follows the
recipient attempts, not the receiving workflow's processing. Matching
`on_machine_state` starts also finish or exhaust their retries before ACK.

### Receiving messages

A new filter joins on the next discovery pass, nominally every two seconds;
messages published before that subscription exists may be missed. On an already
subscribed filter, a waiter added since discovery can receive the next message.
Every received message reads signalstore, including messages for machine-state
subscribers. Without a matching waiter or machine-state subscription, the
collector acknowledges and drops the message.

For each current waiter, the collector makes one Temporal signal call with a
ten-second budget. The SDK may retry transport within that call. After a final
signal failure, the collector logs the failure and moves on. The broker ACK
follows all recipient attempts, even if a signal fails. A failed waiter lookup
triggers a reconnect without ACK; interruption also withholds ACK.
`on_machine_state` starts are separate, briefly retried and deduplicated by
incident key. The collector logs and ACKs an ordinary exhausted start failure;
interruption withholds ACK.

### Broker sessions and diagnostics

The collector uses MQTT 3.1.1 with a persistent session and requests QoS 1.
If that session survives a disconnect, leaving a QoS 1 delivery unacknowledged
lets the broker resend it on reconnect to the same session. Actual delivery QoS
is the lower of publication QoS and broker-granted subscription QoS; a QoS 0
delivery has no ACK to withhold or this recovery, even when QoS 1 was requested.
The collector subscribes wanted filters on every connection, even when resuming
a session; rejected filters are retried without stopping healthy ones. A
filter whose SUBACK was lost remains a cleanup hint in the activity checkpoint,
so the next connection can remove it if no waiter remains. Heartbeats are
best-effort and cannot guarantee cleanup after an abrupt crash. Retained
messages may replay on each reconnect. Activating a different tenant config
version restarts an unpinned collector, even when MQTT settings are unchanged.
QoS 0 messages published during that gap may be lost. Publisher retries or
interruption after some handoffs can also produce duplicates; the collector
does not deduplicate them.
Changing the broker URL or client ID uses a different session. Messages queued
in the old session do not transfer to the new one. The ordered delivery callback
handles recipient calls synchronously, so a burst can delay PINGRESP and SUBACK
past the client's ten-second ping or subscribe timeout, ending the collector
attempt and redelivering unacknowledged QoS 1 messages; impact is unmeasured.

MQTT delivery logs use payload byte counts rather than payload bodies and retain
topics, recipient identities, outcomes and errors. Topics, identifiers and
errors may still contain sensitive data; restrict log access and retention
accordingly. Look for the `schedule_mqtt_ensure_connected` schedule, the
`mqtt/collect` workflow and the `MQTT subscription rejected by broker` or
`MQTT subscription rejected by client` warnings when diagnosing missing
messages. The `maestro_mqtt_consumer_health_checks_total` counter records
collector activity completions: `outcome=config_changed` when a config change ends an
activity successfully and `outcome=error` when it fails. It is not a periodic
connection-health sample. Update dashboard filters for the former
`outcome=connected` label to `outcome=config_changed`.

### Workflow upgrade compatibility

Earlier `on_topic` runs that recorded `mqtt/register` may fail replay after the
registration cutover. Existing `mqtt/deregister-workflow` commands complete as
no-ops even when cleanup runs more than once; new workflows do not schedule
them. The former `ensure_connected` workflow remains registered so scheduled
runs can finish or fail rather than stall. Its activity fails non-retryably
without opening a broker connection. Check running workflows and histories
before upgrading.
