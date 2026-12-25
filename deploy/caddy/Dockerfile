# PFAEngine edge image: Caddy v2 + rate-limit (+ optional open-appsec WAF).
#
# Caddy v2.11.4 is pinned deliberately: github.com/580132/caddy-openappsec
# declares caddy v2.11.4 in its go.mod, so this version keeps the optional
# WAF build reproducible. Bump CADDY_VERSION and the two base-image tags
# together.
#
# Build:
#   docker build -t pfaengine/caddy deploy/caddy
#   docker build --build-arg WITH_OPENAPPSEC=true -t pfaengine/caddy-waf deploy/caddy

ARG CADDY_VERSION=2.11.4

FROM caddy:2-builder AS builder

ARG CADDY_VERSION
# Optional WAF module (github.com/580132/caddy-openappsec). Default off:
# the stock build carries only the edge rate-limiter.
ARG WITH_OPENAPPSEC=false

RUN xcaddy build v${CADDY_VERSION} \
        --with github.com/mholt/caddy-ratelimit \
        $( [ "${WITH_OPENAPPSEC}" = "true" ] \
             && printf -- "--with github.com/580132/caddy-openappsec" )

FROM caddy:2-alpine

COPY --from=builder /usr/bin/caddy /usr/bin/caddy

# Same contract as the stock image: Caddyfile at /etc/caddy/Caddyfile,
# certs/state in /data, autosave in /config (both named volumes in compose).
EXPOSE 80 443 443/udp 2019

CMD ["caddy", "run", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"]
