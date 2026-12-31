---
{"schema":1,"id":"AIRA-443","project":"aira","title":"Watch reply: the 5 s write deadline starts before a large reply is encoded, so a slow encode drops the connection","status":"planned","kind":"bug","severity":"P3","assignee":null,"milestone":null,"labels":["daemon"],"hold":true,"relations":[]}
---
TestOversizedWatchReplyIsRefusedByName fails intermittently under -race on a loaded box with 'no response frame ... EOF' (2026-12-31, load average about 90: 1 of 12 runs; the failing run took 5.88 s; 30 of 30 passed without -race). 'make ci' runs without -race.

Likely cause, read from the code and not proven by a fix: internal/daemon/server.go stamps SetWriteDeadline(now + watchWriteTimeout, 5 s) and then calls writeFrame, which encodes the whole reply before it writes a byte. The test's reply is about 20 MB; when the encode takes over 5 s the deadline has already passed, so the small E_DAEMON_RESPONSE_TOO_LARGE frame cannot be sent either and the client sees EOF. A real client with a large reply on a loaded box would see the same.

Direction: start the write budget after the encode (for every writer that uses writeOrRefuseTooLarge), not a longer timeout.
