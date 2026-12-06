## MQTT Broker IoT

The broker is EMQX. The Go service records every device publish and can publish those rows back onto their original topics. Postgres is used when `POSTGRES_HOST` is set. Otherwise Redis is used when `REDIS_HOST`, `REDIS_ADDR`, or `REDIS_URL` is set. With neither set, the broker and dashboard keep running and replay is unavailable.

### Setup
1. install docker, and docker-compose
2. copy .env.example to src/.env
3. point POSTGRES_* at the existing database
4. start docker container: docker-compose up -d

### Event log

On startup the app creates `mqtt_events` when that table is not already there:

| column | type |
| --- | --- |
| id | bigserial |
| topic | text |
| payload | text |
| qos | smallint |
| retained | boolean |
| received_at | timestamptz |

`$SYS` topics and the service heartbeat/command topics are not stored. Set `EVENTS_TABLE` if the Postgres log should live in another table with those columns. Redis stores the same fields under `mqtt:events`. Rows already stored are what replay publishes.

### Replay

`POST /replay` reads matching rows in id order and publishes each payload back to its original topic, QoS, and retained flag. Replayed publishes are not written to the table again.

```bash
curl -u admin:admin -H 'content-type: application/json' \
  -d '{"from":"2026-01-01T00:00:00Z","to":"2026-01-02T00:00:00Z","topic":"dev/+/meters-data","limit":1000}' \
  http://localhost:8000/replay
```

`topic` is an MQTT filter (`+` and trailing `#`). `from` and `to` are RFC3339 and match `received_at`. `limit` defaults to 1000 and caps at 10000.

`GET /events` returns the same selection without publishing. Query keys are `from`, `to`, `topic`, and `limit`.
