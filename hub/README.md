# Hub

The project's Go service.

- Go 1.27, standard library first. Approved modules: `modernc.org/sqlite`,
  `eclipse/paho.mqtt.golang`, `SherClockHolmes/webpush-go`, and
  `golang.org/x/crypto`.
- One process, four parts: ingest (Frigate's MQTT messages), engine (activity
  states; pure logic, no I/O), store (SQLite), and web (pages, server-sent
  events, push, logins).
- Ships as one static binary in a minimal container.
- Tests replay recorded Frigate messages through the engine for one, two, and
  three cameras.
