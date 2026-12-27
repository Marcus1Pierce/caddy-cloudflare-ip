# trusted_proxy module for Caddy (Cloudflare)

Fork of [WeidiDeng/caddy-cloudflare-ip](https://github.com/WeidiDeng/caddy-cloudflare-ip),
maintained at [Marcus1Pierce/caddy-cloudflare-ip](https://github.com/Marcus1Pierce/caddy-cloudflare-ip).
Original work © Weidi Deng, licensed under the Apache License 2.0 (see `LICENSE`).

This module retrieves Cloudflare IPs from their official website, [ipv4](https://www.cloudflare.com/ips-v4) and [ipv6](https://www.cloudflare.com/ips-v6).
It is supported from Caddy v2.6.3 onwards; this fork targets Caddy v2.11.x (Go 1.26+).

# Install

Build a custom Caddy binary with this module:

```
xcaddy build --with github.com/Marcus1Pierce/caddy-cloudflare-ip
```

Or download a custom build from [caddyserver.com/download](https://caddyserver.com/download).

# Example config

Put the following config in the global `servers` options block:

```
{
	servers {
		trusted_proxies cloudflare {
			interval 12h
			timeout 15s
		}
	}
}
```

# Defaults

| Name     | Description                                            | Type     | Default    |
|----------|--------------------------------------------------------|----------|------------|
| interval | How often Cloudflare IP lists are retrieved            | duration | 1h         |
| timeout  | Maximum time to wait to get a response from Cloudflare | duration | no timeout |

# Behavior

The IP ranges are fetched synchronously during provisioning, so they are
ready when the first request is handled. If the initial fetch fails,
Caddy provisioning fails instead of silently running with an empty
trusted-proxy list. During runtime refreshes, a failed fetch is logged
and the previous list continues to be used.
