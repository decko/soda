# Pi parser fixtures

`pi-stream.jsonl` is a **hand-authored minimal fixture**, not a capture from a
real Pi run. Its event names and payload shapes follow Pi 1.8.0's JSONL mode
(`session`, `turn_start`, `message_start`/`message_update`/`message_end`,
`turn_end`, `agent_settled`), kept small so parser tests stay readable.

Real captures from Pi 1.8.0 (failed-turn retry ordering, stderr strings) live
inline in `internal/runner/pi_test.go` next to the tests that use them.
