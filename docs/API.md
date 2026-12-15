# HTTP API (v1)

Base path `/api/v1`. JSON in and out. Authenticate with `Authorization: Bearer <token>` (login token or API token). Errors are `{"error": "<actionable message>"}`. Unknown JSON fields are rejected.

| Method & path | Who | Purpose |
|---|---|---|
| `POST /auth/login` `{username,password}` | anyone (rate limited: 5 failures -> 1 min) | returns `{token,user}` (30-day login token) |
| `GET /auth/oidc/providers` | anyone | enabled SSO providers (`id`, `name` only) |
| `GET /auth/oidc/{id}/start?redirect_to=` | anyone (browser) | starts OIDC authorization code + PKCE; sets a state cookie, so the callback must return to the same browser. `redirect_to` may be a relative path or a native loopback `http://127.0.0.1:<port>/...` callback |
| `GET /auth/oidc/{id}/callback` | IdP redirect | verifies the ID token (RS256/ES256 via JWKS, issuer, audience, expiry, nonce), links or auto-provisions the account, then redirects with the login token |
| `GET /me`, `PUT /me/password` `{current,new}` | user | profile; changing the password revokes all login tokens |
| `GET/POST /tokens`, `DELETE /tokens/{id}` | user | long-lived API tokens (secret shown once) |
| `GET/POST /users` | admin | list / create (`role`: `user` or `admin`) |
| `GET /drives` | user | drives you can access, with lease, used bytes, live I/O counters |
| `POST /drives` `{name,capacity_bytes,filesystem,partition_scheme,label,profile,write_through,usb_vendor_id,usb_product_id,usb_manufacturer,usb_product}` | admin | create a sparse drive. `filesystem`: `fat32` (default), `exfat`, `raw`; `partition_scheme`: `mbr` (default), `gpt`, `none`; `profile`: `dj` or `generic`. Returns `{drive,warnings}` (e.g. exFAT or GPT on older CDJs) |
| `POST /drives/import?name=&profile=` | admin | create a drive from an uploaded raw disk image (request body or multipart `file`) |
| `GET /drives/{id}` | user | detail incl. filesystem inspection |
| `PATCH /drives/{id}` `{name,write_through,usb_vendor_id,usb_product_id,usb_manufacturer,usb_product}` | admin | rename, toggle write-through (every write fsynced before it is acknowledged), change the USB identity |
| `PUT /drives/{id}/permissions/{userId}` `{access}` | admin | `read`, `write` or `""` to remove |
| `POST /drives/{id}/attach` `{client_id,mode,client_name}` | write access (`mode:"read"`: read access) | acquire the lease; returns `session` (with `session_token`, `needs_check`, `recovered`) and `tunnel` (`host,port,busid,cert_sha256,heartbeat_seconds`). `mode:"read"` presents the device write-protected (SCSI WP). A **fenced** drive is recovered automatically (`recovered:true`) and stays `needs_check` until a client reports a check. `client_name` is how this computer is shown to others |
| `POST /drives/{id}/takeover` `{client_id,client_name,force}` | write access | ask the computer holding the drive to hand it over. 202 `{state:"pending",holder,request}`; `request.remaining_ms` is how long the holder has (30 s, or 10 s when `force`). Returns `free` / `yours` straight away if there is nothing to take over |
| `GET /drives/{id}/takeover?client_id=` | write access | poll a request: `pending`, `declined` (`message` = the holder's reason), `free` (connect now), `busy` (server snapshot or backup running), `none`. Once the deadline has passed this hands the drive over: the holder's session is closed as `taken_over` and the drive is freed with `needs_check` set |
| `DELETE /drives/{id}/takeover?client_id=` | write access | withdraw a request |
| `GET /sessions/{id}/status` | session owner | polled by the holder: `{active, takeover}` while someone is asking; after the session ended, `closed_reason` (`released`, `taken_over`, `recovered`, ...) and `taken_over` `{by,by_client,forced}` |
| `POST /sessions/{id}/takeover/decline` `{reason}` | session owner | keep the drive; refused (409) if the request was forced |
| `POST /drives/{id}/check-result` `{ok,repaired,detail}` | write access | a client that checked (and if needed repaired) the filesystem reports back; `ok:true` clears `needs_check` |
| `POST /sessions/{id}/heartbeat` | session owner | renew lease (409 if stale) |
| `POST /sessions/{id}/release` `{clean}` | session owner | `clean:true` is refused (409) while the USB device is still attached; `clean:false` is the emergency disconnect and fences the drive |
| `POST /drives/{id}/recover` | admin | clear a fenced lease by hand; drive stays flagged `needs_check` (attach does this automatically) |
| `POST /drives/{id}/check` | admin | structural inspection under an exclusive server lease; clears `needs_check` only if clean |
| `GET/POST /drives/{id}/snapshots` | user / admin | list / take a consistent snapshot (409 if a client holds the drive) |
| `POST /drives/{id}/snapshots/{sid}/restore` `{confirm}` | admin | verifies the snapshot checksum, takes a safety snapshot, then restores; `confirm` must equal the drive name |
| `POST /drives/{id}/clone` `{name}` | admin | independent copy with new USB serial and volume identity |
| `POST /drives/{id}/format` `{confirm,filesystem,partition_scheme,label}` | admin | recreate an empty filesystem after a safety snapshot |
| `POST /drives/{id}/archive`, `/unarchive` | admin | hide and block attach; data kept |
| `GET /drives/{id}/image` | admin | download the full raw disk image (drive held exclusively during the download) |
| `GET /drives/{id}/files?path=&snapshot_id=` | read access | list a directory inside the drive's FAT32/exFAT filesystem (read-only). Refused (409) while a client holds the drive for writing; browse a snapshot instead |
| `GET /drives/{id}/files/download?path=&snapshot_id=` | read access | download one file from the drive or snapshot |
| `GET/PUT/DELETE /drives/{id}/sync-policy` `{provider_id,mode,prefix,sync_on_eject,interval_minutes,keep_snapshots,enabled}` | read / admin | cloud sync policy. `mode`: `image_incremental` (deduplicated chunks + manifest) or `files_sync` (file tree). `keep_snapshots` prunes only snapshots cloud sync took itself |
| `POST /drives/{id}/sync` | admin | run a sync now (202 + job) |
| `POST /drives/{id}/cloud-restore` `{provider_id,prefix,manifest_key,confirm}` | admin | restore an `image_incremental` backup over the drive after a safety snapshot; `confirm` must equal the drive name |
| `GET /sync-jobs?drive_id=` | read access (admin without `drive_id`) | sync job history and progress |
| `GET /providers/catalog`, `GET/POST /providers`, `POST /providers/{id}/test`, `DELETE /providers/{id}` | admin | storage backends: `local` (path or mounted NAS dataset), `s3` (AWS, MinIO, R2, B2), `webdav`, `rclone` (Google Drive, OneDrive, Dropbox, SFTP, SMB, ...). Credentials are stored AES-256-GCM encrypted and never returned |
| `GET/POST /webhooks`, `DELETE /webhooks/{id}`, `POST /webhooks/{id}/test`, `GET /webhooks/{id}/deliveries` | admin | outbound event webhooks, HMAC-SHA256 signed when a secret is set |
| `GET/POST /oidc-providers`, `DELETE /oidc-providers/{id}` | admin | configure OIDC single sign-on |
| `GET /events?limit=&drive=` | user (admin without `drive`) | recent persisted events |
| `GET /events/stream` | user | Server-Sent Events; `?token=` accepted for browsers (tokens in URLs can appear in proxy access logs; prefer the header outside a browser) |
| `GET /system` | admin | version, uptime, storage, lease and tunnel counts |
| `GET /system/updates?refresh=1` | admin | newer server image / Mac app on GitHub Releases |
| `GET /system/diagnostics` | admin | `tar.gz` diagnostic bundle with secrets redacted |
| `GET /metrics` | admin | Prometheus text format |
| `GET /healthz` | anyone | liveness + database ping |

## Data plane

TLS 1.3 on `tunnel.port`. Pin the certificate by SHA-256 of the leaf (`tunnel.cert_sha256`). Send one line `DRTUN1 <session_token>\n`; the server answers `OK\n` or `ERR <reason>\n`. After `OK` the connection carries exactly one USB/IP request (device list, or import followed by the URB stream) for bus id `tunnel.busid`. Reconnecting with the same session token takes over from the previous connection. Opening several connections is fine; only one can hold the device.

**Resuming after a network drop.** `DRTUN1 <session_token> RESUME\n` continues the URB stream of the session's imported device on a new connection, with no import step. The client resends every request it has not had an answer to; the server executes each sequence number once, replays cached replies for requests it already finished, and completes requests still in flight. The USB host never sees the drop. `ERR nothing to resume` means the session has no device to resume (for example it was handed to another computer).

## Event types

`drive.created|imported|cloned|archived|restored|formatted|checked|check_failed|takeover_requested|takeover_declined|taken_over`, `session.attached|released`, `lease.fenced|recovered` (`automatic` when attach did it), `snapshot.created|restored`, `drive.flush_failed`, `sync.started|completed|failed|restored|policy_updated`, `provider.created`, `user.created`, `auth.login_failed|oidc_login`.
