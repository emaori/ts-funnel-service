#!/usr/bin/env bash
# Host-side Docker discovery for Prometheus file_sd. Never logs container env.
set -euo pipefail

target_file=${TS_FUNNEL_TARGET_FILE:-/var/lib/prometheus/targets/ts-funnel.json}
preferred_network=${TS_FUNNEL_DISCOVERY_NETWORK:-}
deployment_host=${TS_FUNNEL_DISCOVERY_HOST:-$(hostname)}
deployment_environment=${TS_FUNNEL_DISCOVERY_ENVIRONMENT:-production}

mkdir -p "$(dirname "$target_file")"
exec 9>"${target_file}.lock"
flock -n 9 || exit 0
temporary_file=$(mktemp "${target_file}.tmp.XXXXXX")
trap 'rm -f "$temporary_file"' EXIT

container_ids=$(docker ps -aq)
if [[ -z "$container_ids" ]]; then
    printf '[]\n' > "$temporary_file"
else
    # Docker IDs contain only hexadecimal characters; read them as an array.
    mapfile -t ids <<< "$container_ids"
    docker inspect "${ids[@]}" | jq --sort-keys \
        --arg network "$preferred_network" \
        --arg host "$deployment_host" \
        --arg environment "$deployment_environment" '
        def monitoring_label($key):
            (.Config.Labels // {})["io.ts-funnel-service.monitoring." + $key];
        def is_funnel:
            monitoring_label("enabled") != "false" and (
                monitoring_label("enabled") == "true" or
                .Config.Labels["org.opencontainers.image.source"] ==
                    "https://github.com/emaori/ts-funnel-service" or
                (.Config.Image | test("^ghcr.io/emaori/ts-funnel-service(:|@|$)"))
            );
        def metrics_port:
            ([.Config.Env[]? | select(startswith("METRICS_LISTEN_ADDRESS="))]
                | last // "METRICS_LISTEN_ADDRESS=0.0.0.0:9090")
            | (capture(":(?<port>[0-9]+)$").port // error("invalid metrics listen address"))
            | tonumber
            | if . >= 1 and . <= 65535 then . else error("invalid metrics port") end;
        map(select(is_funnel)) | map(
            . as $container |
            (.Name | ltrimstr("/")) as $name |
            (monitoring_label("service") //
                ($name | sub("^ts-funnel-"; "") | sub("-ts-funnel$"; ""))) as $service |
            (.NetworkSettings.Networks // {} | to_entries
                | map(select(.value.IPAddress != null and .value.IPAddress != ""))
                | sort_by([if .key == $network then 0 else 1 end, .key])
                | .[0].value.IPAddress // null) as $ip |
            metrics_port as $port |
            {
                targets: [if $container.State.Running and $ip != null
                    then $ip + ":" + ($port | tostring)
                    else "127.0.0.1:0" end],
                labels: {
                    instance: $name,
                    service_name: $service,
                    environment: $environment,
                    host: $host
                }
            }
        ) | sort_by(.labels.instance)
    ' > "$temporary_file"
fi

# Atomic replacement lets Prometheus watch changes without configuration reloads.
chmod 0644 "$temporary_file"
if [[ -f "$target_file" ]] && cmp -s "$temporary_file" "$target_file"; then
    changed=false
else
    mv -f "$temporary_file" "$target_file"
    changed=true
fi
printf 'ts-funnel discovery: targets=%s changed=%s\n' \
    "$(jq length "$target_file")" "$changed"
