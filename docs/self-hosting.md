# Self-Hosting MySync

Run your own MySync server and pair your browsers with it. The server is
a single Go binary (or Docker image) with a SQLite database; TLS is
terminated at your reverse proxy. See the production deployment section
of the [README](../README.md) for environment variables, Docker Compose,
backup/restore, and the security model — read that before trusting an
instance with your browsing data.

## nginx reverse proxy example

Adjust `server_name` and certificate paths, then set in the server env:

```ini
TRUST_PROXY=true
DOMAIN=mysync.example.com
```

`DOMAIN` is required if you enable SMTP: emailed sign-in links are
built from it, and without it credential email fails closed (`503`)
rather than trusting the request `Host` header. Sync, pairing codes
and invite tokens keep working either way.

The MySync container/binary must listen on `127.0.0.1:8787` only
(`docker-compose.yml` does this by default), so the plaintext port is
never reachable from the network.

```nginx
# Sample nginx reverse proxy for MySync (TLS terminated at nginx).
# Adjust server_name and certificate paths, then set in the server env:
#   TRUST_PROXY=true
#   DOMAIN=mysync.example.com
# The MySync container/binary must listen on 127.0.0.1:8787 only
# (docker-compose.yml does this by default).

server {
    listen 443 ssl;
    http2 on;
    server_name mysync.example.com;

    ssl_certificate     /etc/letsencrypt/live/mysync.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/mysync.example.com/privkey.pem;

    # Align with MAX_BODY_BYTES (default 2 MiB).
    client_max_body_size 2m;

    location / {
        proxy_pass http://127.0.0.1:8787;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        # Append (not replace) so the server can take the last hop as the
        # real client IP when TRUST_PROXY=true.
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
    }

    # Realtime WebSocket + SSE: upgrade headers, no buffering, long
    # read timeout so idle streams are not cut by nginx.
    location /realtime/ {
        proxy_pass http://127.0.0.1:8787;
        proxy_http_version 1.1;
        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection "upgrade";
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_buffering off;
        proxy_cache off;
        proxy_read_timeout 1h;
        proxy_send_timeout 1h;
    }

    # /metrics is localhost-only in the server; never proxy it publicly.
    location = /metrics {
        return 404;
    }
}

server {
    listen 80;
    server_name mysync.example.com;
    return 301 https://$host$request_uri;
}
```

Key points the example enforces:

- `X-Forwarded-For` is appended, not replaced, so the server can take the
  last hop as the real client IP when `TRUST_PROXY=true` (rate limits and
  the localhost-only `/metrics` gate depend on it).
- `/realtime/` gets WebSocket upgrade headers, buffering off (Firefox SSE
  events must not sit in nginx's buffer), and long read/send timeouts.
- `/metrics` is never proxied publicly.
- `client_max_body_size 2m` aligns with the server's `MAX_BODY_BYTES`
  default.
