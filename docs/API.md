# HTTP API (v1)

Base path `/api/v1`. JSON in and out. Authenticate with `Authorization: Bearer <token>` (login token or API token). Errors are `{"error": "<actionable message>"}`. Unknown JSON fields are rejected.

| Method & path | Who | Purpose |
|---|---|---|
| `POST /auth/login` `{username,password}` | anyone (rate limited: 5 failures -> 1 min) | returns `{token,user}` (30-day login token) |
| `GET /me`, `PUT /me/password` `{current,new}` | user | profile; changing the password revokes all login tokens |
| `GET/POST /tokens`, `DELETE /tokens/{id}` | user | long-lived API tokens (secret shown once) |
| `GET/POST /users` | admin | list / create (`role`: `user` or `admin`) |
| `GET /drives` | user | drives you can access, with lease, used bytes, live I/O counters |
| `POST /drives` `{name,capacity_bytes,label,profile}` | admin | create (sparse FAT32/MBR; `profile`: `dj` or `generic`) |
| `GET /drives/{id}` | user | detail incl. filesystem inspection |
| `PATCH /drives/{id}` `{name}` | admin | rename |
| `PUT /drives/{id}/permissions/{userId}` `{access}` | admin | `read`, `write` or `""` to remove |
| `POST /drives/{id}/attach` `{client_id}` | write access | acquire the write lease; returns `session` (with `session_token`) and `tunnel` (`host,port,busid,cert_sha256,heartbeat_seconds`) |
| `POST /sessions/{id}/heartbeat` | session owner | renew lease (409 if stale) |
| `POST /sessions/{id}/release` `{clean}` | session owner | `clean:true` is refused (409) while the USB device is still attached; `clean:false` is the emergency disconnect and fences the drive |
| `POST /drives/{id}/recover` | admin | clear a fenced lease; drive stays flagged `needs_check` |
| `POST /drives/{id}/check` | admin | structural inspection under an exclusive server lease; clears `needs_check` only if clean |
| `GET/POST /drives/{id}/snapshots` | user / admin | list / take a consistent snapshot (409 if a client holds the drive) |
| `POST /drives/{id}/snapshots/{sid}/restore` `{confirm}` | admin | verifies the snapshot checksum, takes a safety snapshot, then restores; `confirm` must equal the drive name |
| `POST /drives/{id}/clone` `{name}` | admin | independent copy with new USB serial and volume identity |
| `POST /drives/{id}/format` `{confirm}` | admin | recreate an empty filesystem after a safety snapshot |
| `POST /drives/{id}/archive`, `/unarchive` | admin | hide and block attach; data kept |
| `GET /drives/{id}/image` | admin | download the full raw disk image (drive held exclusively during the download) |
| `GET /events?limit=&drive=` | user (admin without `drive`) | recent persisted events |
| `GET /events/stream` | user | Server-Sent Events; `?token=` accepted for browsers (tokens in URLs can appear in proxy access logs; prefer the header outside a browser) |
| `GET /system` | admin | version, uptime, storage, lease and tunnel counts |
| `GET /metrics` | admin | Prometheus text format |
| `GET /healthz` | anyone | liveness + database ping |

## Data plane

TLS 1.3 on `tunnel.port`. Pin the certificate by SHA-256 of the leaf (`tunnel.cert_sha256`). Send one line `DRTUN1 <session_token>\n`; the server answers `OK\n` or `ERR <reason>\n`. After `OK` the connection carries exactly one USB/IP request (device list, or import followed by the URB stream) for bus id `tunnel.busid`. Reconnecting with the same session token takes over from the previous connection. Opening several connections is fine; only one can hold the device.

## Event types

`drive.created|cloned|archived|restored|formatted|checked`, `session.attached|released`, `lease.fenced|recovered`, `snapshot.created|restored`, `drive.flush_failed`, `user.created`, `auth.login_failed`.
