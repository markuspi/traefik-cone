<div align="center">

  <img src="./.assets/icon.png" width="150" alt="Traefik Cone Plugin Icon">

</div>

# Traefik Cone Plugin

This plugin manages dynamic IP allowlists.
IPs get allowlisted by browsing an endpoint with a token and are removed after a configurable expiration time.
Each token grants access to its own set of groups.

## Installation

``` yaml
# static.yaml
experimental:
  plugins:
    traefik-cone:
      moduleName: "github.com/markuspi/traefik-cone"
      version: "v1.2.0"

providers:
  plugin:
    traefik-cone:
      # config options
      expiration: "24h"
      # tokens need at least 16 characters, e.g. from `openssl rand -hex 24`
      tokens:
        - token: "<token for everything>"
          groups: [admin, media, games]
        - token: "<token for media and games>"
          groups: [media, games]
        - token: "<token for games>"
          groups: [games]
```

### Tokens from environment variables

Instead of `token`, an entry can use `tokenEnv` to name an environment variable of the Traefik process.
This keeps secrets out of the configuration file and out of the configuration that Traefik prints to its debug log.

``` yaml
# static.yaml
      tokens:
        - tokenEnv: CONE_TOKEN_ALL
          groups: [admin, media, games]
        - tokenEnv: CONE_TOKEN_GAMES
          groups: [games]
```

``` yaml
# docker-compose.yaml, with the values in an untracked .env file
services:
  traefik:
    environment:
      - CONE_TOKEN_ALL
      - CONE_TOKEN_GAMES
```

Variables are read at startup. Traefik does not start if one is unset or empty.

## Usage

- Create a router to expose the unlocking service `service@plugin-traefik-cone`.
You may restrict the route to a certain subpath or add authentication middlewares.
- Add the HTTP or TCP middleware `middleware-<group>@plugin-traefik-cone` to the routes that you want to protect.
  A middleware exists for every group that a token mentions.
- Browsing `https://cone.example.com/?token=<token>` adds your IP to the allowlist of the token's groups.
  Note that tokens in URLs show up in access logs.

``` yaml
# dynamic.yaml
http:
  routers:
    unlock-endpoint:
      # the route to get allowlisted
      rule: "Host(`cone.example.com`)"
      service: "service@plugin-traefik-cone"
    
    protected-http-endpoint:
      # ...
      middlewares:
        - "middleware-games@plugin-traefik-cone"

tcp:
  routers:
    protected-tcp-endpoint:
      # ...
      middlewares:
        - "middleware-games@plugin-traefik-cone" 
```

## Upgrading from v1.1

v1.2.0 is not backwards compatible:

- At least one entry in `tokens` is required, and unlocking needs `?token=<token>`.
- `middleware@plugin-traefik-cone` is replaced by `middleware-<group>@plugin-traefik-cone`.
- Previously allowlisted IPs are dropped.
