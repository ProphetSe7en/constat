#!/bin/bash
# constat.sh — Docker Container Monitor
# Listens to Docker events, sends batched Discord notifications,
# and auto-restarts unhealthy containers (label-gated).

#=============================================================================
# LOAD CONFIGURATION
#=============================================================================
# Supports three modes:
#   1. Standalone: loads constat.conf from script directory
#   2. Container with mounted config: loads /config/constat.conf
#   3. Container with env vars only: no config file needed
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CONFIG_FILE="${CONFIG_FILE:-$SCRIPT_DIR/constat.conf}"
[ -f "$CONFIG_FILE" ] || CONFIG_FILE="/config/constat.conf"
[ -f "$CONFIG_FILE" ] && source "$CONFIG_FILE"

# Copy sample config to /config for user reference
[ -d "/config" ] && [ -f "/constat.conf.sample" ] && cp -f /constat.conf.sample /config/constat.conf.sample

# Defaults — env vars and config values take precedence
ENABLE_DISCORD="${ENABLE_DISCORD:-true}"
DISCORD_WEBHOOK_STATE="${DISCORD_WEBHOOK_STATE:-}"
DISCORD_WEBHOOK_HEALTH="${DISCORD_WEBHOOK_HEALTH:-}"
DISCORD_WEBHOOK_MAINTENANCE="${DISCORD_WEBHOOK_MAINTENANCE:-}"
BOT_NAME="${BOT_NAME:-Constat}"
CONSTAT_VERSION="${CONSTAT_VERSION:-dev}"
SERVER_LABEL="${SERVER_LABEL:-Unraid}"
COLOR_STARTED="${COLOR_STARTED:-2ecc71}"
COLOR_STOPPED="${COLOR_STOPPED:-95a5a6}"
COLOR_DIED="${COLOR_DIED:-ed4245}"
COLOR_UNHEALTHY="${COLOR_UNHEALTHY:-ed4245}"
COLOR_RECOVERED="${COLOR_RECOVERED:-2ecc71}"
COLOR_RESTARTING="${COLOR_RESTARTING:-e67e22}"
BATCH_WINDOW="${BATCH_WINDOW:-5}"
EXCLUDE_CONTAINERS="${EXCLUDE_CONTAINERS:-constat}"
RESTART_LABEL="${RESTART_LABEL:-constat.restart}"
RESTART_COOLDOWN="${RESTART_COOLDOWN:-300}"
MAX_RESTARTS="${MAX_RESTARTS:-3}"
SUMMARY_INTERVAL="${SUMMARY_INTERVAL:-21600}"  # 6 hours

# Gotify defaults
GOTIFY_ENABLED="${GOTIFY_ENABLED:-false}"
GOTIFY_URL="${GOTIFY_URL:-}"
GOTIFY_TOKEN="${GOTIFY_TOKEN:-}"
GOTIFY_PRIORITY_CRITICAL="${GOTIFY_PRIORITY_CRITICAL:-true}"
GOTIFY_PRIORITY_WARNING="${GOTIFY_PRIORITY_WARNING:-true}"
GOTIFY_PRIORITY_INFO="${GOTIFY_PRIORITY_INFO:-false}"
GOTIFY_CRITICAL_VALUE="${GOTIFY_CRITICAL_VALUE:-8}"
GOTIFY_WARNING_VALUE="${GOTIFY_WARNING_VALUE:-5}"
GOTIFY_INFO_VALUE="${GOTIFY_INFO_VALUE:-3}"

#=============================================================================
# LOCKFILE
#=============================================================================
LOCKFILE="/tmp/constat.lock"
exec 9>"$LOCKFILE"
if ! flock -n 9; then
    echo "Another instance is already running. Exiting."
    exit 0
fi

#=============================================================================
# GLOBALS
#=============================================================================
declare -a EVENT_BUFFER=()
declare -A UNHEALTHY_CONTAINERS=()
declare -A RECENTLY_STARTED=()
QUIET_FILE="/tmp/constat-quiet.tsv"  # containers the web UI is updating right now
TIMER_PID=""
EVENTS_PID=""
RUNNING=true
declare -A NET_PARENT_DOWN=()
LAST_NET_PARENT_POLL=0
NET_PARENT_POLL_INTERVAL=30

#=============================================================================
# HELPER FUNCTIONS
#=============================================================================
log() {
    echo "[$(date '+%Y-%m-%d %H:%M:%S')] $*"
}

log_summary() {
    local hlist=() rlist=()
    while read -r cname; do
        [ -z "$cname" ] && continue
        should_exclude "$cname" && continue
        local has_health
        has_health=$(docker inspect --format '{{if .State.Health}}true{{end}}' "$cname" 2>/dev/null)
        [ "$has_health" != "true" ] && continue
        hlist+=("$cname")
        local label
        label=$(docker inspect --format '{{index .Config.Labels "'"$RESTART_LABEL"'"}}' "$cname" 2>/dev/null)
        [ "$label" = "true" ] && rlist+=("$cname")
    done < <(docker ps --format '{{.Names}}')

    log "SUMMARY: Healthcheck active (${#hlist[@]}): ${hlist[*]:-none}"
    log "SUMMARY: Auto-restart enabled (${#rlist[@]}): ${rlist[*]:-none}"
}

should_exclude() {
    local name="${1,,}"  # lowercase for case-insensitive match
    IFS=',' read -ra EXCLUDES <<< "${EXCLUDE_CONTAINERS,,}"
    for ex in "${EXCLUDES[@]}"; do
        ex=$(echo "$ex" | xargs)  # trim whitespace
        [ "$name" = "$ex" ] && return 0
    done
    return 1
}

# While the web UI updates a container, its stops and starts are not news. The
# web UI sends one message with the result instead. The old and a failed new
# container carry a name ending for as long as the swap lasts.
# Right after an update only late starts and stops are left out: pass "health"
# as the second argument to let a container that turns unhealthy through.
being_updated() {
    case "$1" in *-constat-old|*-constat-failed|*-constat-updater|constat-unraid-status|constat-disks) return 0 ;; esac
    [ -s "$QUIET_FILE" ] || return 1
    local n until state now
    now=$(date +%s)
    while IFS=$'\t' read -r n until state; do
        [ "$n" = "$1" ] || continue
        [ "$2" = "health" ] && [ "$state" = "late" ] && return 1
        [ "$now" -lt "${until:-0}" ] && return 0
    done < "$QUIET_FILE"
    return 1
}

# Auto-restart itself is done by the Go web UI (RestartManager). The script
# only needs to know whether a container has it switched on, to label the
# unhealthy line in the Discord health batch.
auto_restart_on() {
    local name="$1"
    should_exclude "$name" && return 1
    local label
    label=$(docker inspect --format '{{index .Config.Labels "'"$RESTART_LABEL"'"}}' "$name" 2>/dev/null)
    [ "$label" != "true" ] && return 1
    local disabled_file="/config/restart_disabled.json"
    if [ -f "$disabled_file" ] && command -v jq > /dev/null 2>&1; then
        jq -e --arg n "$name" 'index($n) != null' "$disabled_file" > /dev/null 2>&1 && return 1
    fi
    return 0
}

#=============================================================================
# NETWORK PARENT MONITORING
#=============================================================================
network_parent_check() {
    local now
    now=$(date +%s)
    if [ $((now - LAST_NET_PARENT_POLL)) -lt "$NET_PARENT_POLL_INTERVAL" ]; then
        return 0
    fi
    LAST_NET_PARENT_POLL=$now

    # Single docker call: get name, network mode, and state for all containers
    local inspect_output
    inspect_output=$(docker ps -aq | xargs -r docker inspect --format '{{.Name}}|{{.HostConfig.NetworkMode}}|{{.State.Status}}' 2>/dev/null) || return 0

    # Build state map and dependency map
    local -A state_map=()
    local -A dep_map=()
    while IFS='|' read -r cname netmode cstate; do
        [ -z "$cname" ] && continue
        cname="${cname#/}"
        state_map[$cname]="$cstate"
        if [[ "$netmode" == container:* ]]; then
            dep_map[$cname]="${netmode#container:}"
        fi
    done <<< "$inspect_output"

    # Resolve parent refs and check state
    for dependent in "${!dep_map[@]}"; do
        should_exclude "$dependent" && continue
        local parent_ref="${dep_map[$dependent]}"

        # Resolve: parent_ref may be a container ID, resolve to name
        local parent_name="$parent_ref"
        if [ -z "${state_map[$parent_ref]+x}" ]; then
            local resolved
            resolved=$(docker inspect --format '{{.Name}}' "$parent_ref" 2>/dev/null) || continue
            parent_name="${resolved#/}"
        fi

        local parent_state="${state_map[$parent_name]:-unknown}"
        local dep_state="${state_map[$dependent]:-unknown}"

        being_updated "$dependent" && continue
        being_updated "$parent_name" && continue

        # Only care about running dependents
        [ "$dep_state" != "running" ] && continue

        if [ "$parent_state" != "running" ]; then
            # Parent is down — notify if not already tracked
            if [ -z "${NET_PARENT_DOWN[$dependent]+x}" ]; then
                NET_PARENT_DOWN[$dependent]="$parent_name"
                EVENT_BUFFER+=("state|NetworkDown|$COLOR_DIED|$dependent — network parent $parent_name is down")
                log "EVENT: $dependent network parent ($parent_name) is down"
                emit_ui_event "$dependent" "network" "net-down" "Network parent $parent_name is down"
                reset_timer
            fi
        else
            # Parent is running — notify recovery if previously down
            if [ -n "${NET_PARENT_DOWN[$dependent]+x}" ]; then
                unset 'NET_PARENT_DOWN[$dependent]'
                EVENT_BUFFER+=("state|NetworkRecovered|$COLOR_STARTED|$dependent — network parent $parent_name is back")
                log "EVENT: $dependent network parent ($parent_name) recovered"
                emit_ui_event "$dependent" "network" "net-up" "Network parent $parent_name recovered"
                reset_timer
            fi
        fi
    done
}

#=============================================================================
# UI EVENTS
#=============================================================================
emit_ui_event() {
    local container="$1" type="$2" action="$3" detail="$4"
    curl -sS -X POST "http://localhost:7890/api/events" \
        -H "Content-Type: application/json" \
        -d "$(jq -n --arg c "$container" --arg t "$type" --arg a "$action" --arg d "$detail" \
            '{container:$c, type:$t, action:$a, detail:$d}')" \
        > /dev/null 2>&1 || true
}

#=============================================================================
# GOTIFY NOTIFICATION
#=============================================================================
send_gotify() {
    [ "$GOTIFY_ENABLED" != "true" ] && return 0
    [ -z "$GOTIFY_URL" ] && return 0
    [ -z "$GOTIFY_TOKEN" ] && return 0

    local title="$1" message="$2" level="$3"

    # Check if this priority level is enabled, and map to user-configured value
    local priority
    case "$level" in
        8) [ "$GOTIFY_PRIORITY_CRITICAL" != "true" ] && return 0; priority="$GOTIFY_CRITICAL_VALUE" ;;
        5) [ "$GOTIFY_PRIORITY_WARNING" != "true" ] && return 0; priority="$GOTIFY_WARNING_VALUE" ;;
        3) [ "$GOTIFY_PRIORITY_INFO" != "true" ] && return 0; priority="$GOTIFY_INFO_VALUE" ;;
        *) priority="$level" ;;
    esac

    local payload
    payload=$(jq -n \
        --arg title "$title" \
        --arg message "$message" \
        --argjson priority "$priority" \
        '{title: $title, message: $message, priority: $priority, extras: {"client::display": {contentType: "text/markdown"}}}')

    curl -sS -X POST "${GOTIFY_URL%/}/message?token=${GOTIFY_TOKEN}" \
        -H "Content-Type: application/json" \
        -d "$payload" > /dev/null 2>&1 || true
}

#=============================================================================
# DISCORD NOTIFICATION
#=============================================================================
send_discord() {
    [ "$ENABLE_DISCORD" != "true" ] && return 0

    local webhook="$1"
    local author="$2"
    local field_name="$3"
    local field_value="$4"
    local color_hex="$5"

    local color_dec=$((16#$color_hex))
    local ts
    ts=$(date -u +%Y-%m-%dT%H:%M:%S.000Z)

    local payload
    payload=$(jq -n \
        --arg bot "$BOT_NAME" \
        --arg author "$author" \
        --arg fname "$field_name" \
        --arg fval "$field_value" \
        --arg footer "Constat v${CONSTAT_VERSION} by ProphetSe7en" \
        --arg ts "$ts" \
        --argjson color "$color_dec" \
        '{
            username: $bot,
            embeds: [{
                author: {name: $author},
                color: $color,
                fields: [{name: $fname, value: $fval, inline: false}],
                footer: {text: $footer},
                timestamp: $ts
            }]
        }')

    curl -sS -X POST "$webhook" -H "Content-Type: application/json" -d "$payload" > /dev/null 2>&1 || true
}

#=============================================================================
# BATCH FLUSH
#=============================================================================
flush_batch() {
    [ ${#EVENT_BUFFER[@]} -eq 0 ] && return 0

    # Categorize events
    local -A state_lines=()
    local -A health_lines=()
    local -A state_counts=()
    local -A health_counts=()
    local -A state_colors=()
    local -A health_colors=()

    for entry in "${EVENT_BUFFER[@]}"; do
        # Format: "type|category|color|line"
        local type category color line
        IFS='|' read -r type category color line <<< "$entry"

        if [ "$type" = "state" ]; then
            state_lines[$category]+="$line"$'\n'
            state_counts[$category]=$(( ${state_counts[$category]:-0} + 1 ))
            state_colors[$category]="$color"
        elif [ "$type" = "health" ]; then
            health_lines[$category]+="$line"$'\n'
            health_counts[$category]=$(( ${health_counts[$category]:-0} + 1 ))
            health_colors[$category]="$color"
        fi
    done

    # Send state change embeds in logical order
    local ordered_states="NetworkDown Stopped Died Killed Paused Restarted Unpaused Started NetworkRecovered"
    for category in $ordered_states; do
        [ -z "${state_lines[$category]}" ] && continue
        local count=${state_counts[$category]}
        local lines="${state_lines[$category]}"
        local color="${state_colors[$category]}"
        lines="${lines%$'\n'}"  # trim trailing newline

        send_discord "$DISCORD_WEBHOOK_STATE" \
            "🔄 $BOT_NAME: State Change" \
            "$category ($count)" \
            '```'"$lines"'```' \
            "$color"

        # Gotify: map state categories to severity (skip Restarted — already covered by health/memory restart notifications)
        if [ "$category" != "Restarted" ]; then
            local gotify_priority=3
            case "$category" in
                Died|NetworkDown|Killed) gotify_priority=8 ;;
            esac
            local gotify_lines
            gotify_lines=$(echo "$lines" | sed 's/^\([^ ]*\)/\*\*\1\*\*/')
            send_gotify "$BOT_NAME: $category" "$gotify_lines" "$gotify_priority"
        fi

        log "Discord: State Change — $category ($count)"
    done

    # Send health embeds
    for category in "${!health_lines[@]}"; do
        local count=${health_counts[$category]}
        local lines="${health_lines[$category]}"
        local color="${health_colors[$category]}"
        lines="${lines%$'\n'}"

        send_discord "$DISCORD_WEBHOOK_HEALTH" \
            "⚕ $BOT_NAME: Health Issue" \
            "$category ($count)" \
            '```'"$lines"'```' \
            "$color"

        # Gotify: map health categories to severity
        local gotify_priority=5
        case "$category" in
            Recovered) gotify_priority=3 ;;
        esac
        local gotify_lines
        gotify_lines=$(echo "$lines" | sed 's/^\([^ ]*\)/\*\*\1\*\*/')
        send_gotify "$BOT_NAME: $category" "$gotify_lines" "$gotify_priority"

        log "Discord: Health Issue — $category ($count)"
    done

    # Clear buffer
    EVENT_BUFFER=()
}

reset_timer() {
    # Kill previous timer
    if [ -n "$TIMER_PID" ]; then
        kill "$TIMER_PID" 2>/dev/null
        wait "$TIMER_PID" 2>/dev/null
    fi

    # Start new timer — sends USR1 after BATCH_WINDOW seconds
    (sleep "$BATCH_WINDOW" && kill -USR1 $$ 2>/dev/null) &
    TIMER_PID=$!
}

#=============================================================================
# SIGNAL HANDLERS
#=============================================================================
handle_flush() {
    flush_batch
}

handle_shutdown() {
    log "Shutting down..."
    RUNNING=false
    flush_batch

    # Cleanup
    [ -n "$TIMER_PID" ] && kill "$TIMER_PID" 2>/dev/null
    [ -n "$EVENTS_PID" ] && kill "$EVENTS_PID" 2>/dev/null

    log "Constat stopped."
    exit 0
}

trap 'handle_flush' USR1
trap 'handle_shutdown' SIGTERM SIGINT

#=============================================================================
# MAIN
#=============================================================================
log "Constat starting..."
log "Batch window: ${BATCH_WINDOW}s | Exclude: ${EXCLUDE_CONTAINERS}"
log "Restart label: ${RESTART_LABEL} | Cooldown: ${RESTART_COOLDOWN}s | Max: ${MAX_RESTARTS}"

# Memory watch runs in the web UI (Go), next to CPU watch.

# Startup scan
log_summary
LAST_SUMMARY=$(date +%s)

# Main event loop — reconnects automatically
while $RUNNING; do
    log "Connecting to Docker event stream..."

    # Read timeout: use the shorter of SUMMARY_INTERVAL and NET_PARENT_POLL_INTERVAL
    READ_TIMEOUT="$SUMMARY_INTERVAL"
    if [ "$NET_PARENT_POLL_INTERVAL" -lt "$READ_TIMEOUT" ]; then
        READ_TIMEOUT="$NET_PARENT_POLL_INTERVAL"
    fi

    while read -r -t "$READ_TIMEOUT" event || {
        # read timed out, check periodic summary
        now_s=$(date +%s)
        if [ $((now_s - LAST_SUMMARY)) -ge "$SUMMARY_INTERVAL" ]; then
            log_summary
            LAST_SUMMARY=$now_s
        fi
        network_parent_check
        continue
    }; do
        # Periodic summary check (in case events keep flowing)
        now_s=$(date +%s)
        if [ $((now_s - LAST_SUMMARY)) -ge "$SUMMARY_INTERVAL" ]; then
            log_summary
            LAST_SUMMARY=$now_s
        fi
        network_parent_check

        # Parse event
        action=$(echo "$event" | jq -r '.Action // empty')
        name=$(echo "$event" | jq -r '.Actor.Attributes.name // empty')
        image=$(echo "$event" | jq -r '.Actor.Attributes.image // empty')
        exit_code=$(echo "$event" | jq -r '.Actor.Attributes.exitCode // empty')

        [ -z "$action" ] || [ -z "$name" ] && continue

        # Skip excluded containers
        should_exclude "$name" && continue

        event_kind=""
        [ "$action" = "health_status: unhealthy" ] && event_kind="health"
        if being_updated "$name" "$event_kind"; then
            unset 'UNHEALTHY_CONTAINERS[$name]'
            continue
        fi

        # Categorize action
        # Note: docker stop generates kill → die(0) → stop. We only report:
        #   - stop: graceful stop (covers docker stop)
        #   - die with non-zero exit: unexpected crash
        #   - start: container started
        # kill events are always followed by die/stop, so we skip them.
        # die with exit 0 is part of graceful stop, so we skip it.
        case "$action" in
            start)
                RECENTLY_STARTED[$name]=$(date +%s)
                EVENT_BUFFER+=("state|Started|$COLOR_STARTED|$name exited → running")
                log "EVENT: $name started ($image)"
                LAST_NET_PARENT_POLL=0  # force network parent check
                reset_timer
                ;;
            stop)
                # Docker sends die → stop. Remove any die event for this container
                # from the buffer — signal deaths (137/143) are part of graceful stop.
                cleaned=()
                for entry in "${EVENT_BUFFER[@]}"; do
                    case "$entry" in
                        "state|Died|"*"|$name died"*) ;;
                        *) cleaned+=("$entry") ;;
                    esac
                done
                EVENT_BUFFER=("${cleaned[@]}")
                EVENT_BUFFER+=("state|Stopped|$COLOR_STOPPED|$name running → exited")
                log "EVENT: $name stopped ($image)"
                LAST_NET_PARENT_POLL=0  # force network parent check
                reset_timer
                ;;
            die)
                # Only report truly unexpected deaths:
                # - exit 0 = graceful stop, always skip
                # - exit 137 (SIGKILL) / 143 (SIGTERM) = signal death during stop/restart
                #   If there's already a stop for this container in the buffer, skip it
                if [ -n "$exit_code" ] && [ "$exit_code" != "0" ]; then
                    # Check if this is a signal death alongside a stop event
                    has_stop=false
                    for entry in "${EVENT_BUFFER[@]}"; do
                        case "$entry" in
                            "state|Stopped|"*"|$name running → exited") has_stop=true; break ;;
                            "state|Restarted|"*"|$name restarted") has_stop=true; break ;;
                        esac
                    done
                    if ! $has_stop; then
                        EVENT_BUFFER+=("state|Died|$COLOR_DIED|$name died (exit $exit_code)")
                        log "EVENT: $name died (exit $exit_code) ($image)"
                        reset_timer
                    fi
                fi
                ;;
            restart)
                # Docker sends stop → start → restart. Remove the redundant
                # stop and start events for this container from the buffer.
                cleaned=()
                for entry in "${EVENT_BUFFER[@]}"; do
                    case "$entry" in
                        "state|Stopped|"*"|$name running → exited") ;;
                        "state|Started|"*"|$name exited → running") ;;
                        *) cleaned+=("$entry") ;;
                    esac
                done
                EVENT_BUFFER=("${cleaned[@]}")
                EVENT_BUFFER+=("state|Restarted|$COLOR_RESTARTING|$name restarted")
                log "EVENT: $name restarted ($image)"
                reset_timer
                ;;
            pause)
                EVENT_BUFFER+=("state|Paused|$COLOR_STOPPED|$name running → paused")
                log "EVENT: $name paused ($image)"
                reset_timer
                ;;
            unpause)
                EVENT_BUFFER+=("state|Unpaused|$COLOR_STARTED|$name paused → running")
                log "EVENT: $name unpaused ($image)"
                reset_timer
                ;;
            "health_status: unhealthy")
                UNHEALTHY_CONTAINERS[$name]=1
                restart_info=""
                if auto_restart_on "$name"; then
                    restart_info=" (auto-restart)"
                fi
                EVENT_BUFFER+=("health|Unhealthy|$COLOR_UNHEALTHY|$name healthy → unhealthy${restart_info}")
                log "EVENT: $name unhealthy${restart_info} ($image)"
                reset_timer
                ;;
            "health_status: healthy")
                if [ "${UNHEALTHY_CONTAINERS[$name]}" = "1" ]; then
                    # Was unhealthy — this is a real recovery
                    unset 'UNHEALTHY_CONTAINERS[$name]'
                    EVENT_BUFFER+=("health|Recovered|$COLOR_RECOVERED|$name unhealthy → healthy")
                    log "EVENT: $name recovered ($image)"
                elif [ -n "${RECENTLY_STARTED[$name]}" ]; then
                    # Just started — startup health confirmation
                    unset 'RECENTLY_STARTED[$name]'
                    log "EVENT: $name startup healthy (skipped)"
                else
                    # Periodic healthy after being healthy — skip
                    :
                fi
                ;;
            *)
                # Skip exec_*, create, destroy, attach, detach, top, resize, etc.
                ;;
        esac
    done < <(docker events --filter type=container --format '{{json .}}')

    # docker events exited — reconnect after delay
    if $RUNNING; then
        log "Docker event stream disconnected. Reconnecting in 5s..."
        sleep 5
    fi
done
