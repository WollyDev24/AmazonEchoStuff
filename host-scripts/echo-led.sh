#!/usr/bin/env bash
set -euo pipefail

SERIAL="${ECHO_SERIAL:-G090L91181752X3V}"
FRAME_PATH="/sys/bus/i2c/devices/0-003f/frame"
BRIGHT=100
DELAY=0.03
STEP=2

usage() {
    cat <<'EOF'
Usage: echo-led.sh [options] <command> [args...]

Options:
  -s, --serial <id>     ADB serial or <ip>:5555 (default: $ECHO_SERIAL or G090L91181752X3V)
  -b, --bright <0-100>  Software brightness percentage (default: 100)
  -d, --delay <sec>     Frame delay in seconds (default: 0.03)
  --step <1-10>         Animation step size per frame (default: 2)

Commands:
  solid <hex>                     Set all 12 LEDs to one color (e.g. ff00aa)
  gradient <hex1> <hex2> [...]    Static smooth gradient around the ring
  spin <hex1> <hex2> [...]        Smoothly rotating multi-color gradient
  rainbow                         Smooth spinning rainbow
  breathe <hex1> [hex2]           Pulse a color (or morph smoothly between two)
  off                             Turn all LEDs off
  restore                         Restart Amazon's ledcontroller daemon
EOF
    exit 1
}

while [[ $# -gt 0 ]]; do
    case "$1" in
        -s|--serial) SERIAL="$2"; shift 2 ;;
        -b|--bright) BRIGHT="$2"; shift 2 ;;
        -d|--delay)  DELAY="$2"; shift 2 ;;
        --step)      STEP="$2"; shift 2 ;;
        -h|--help)   usage ;;
        *) break ;;
    esac
done

[[ $# -ge 1 ]] || usage
CMD="$1"; shift

R=(); G=(); B=()

parse_colors() {
    local c
    for c in "$@"; do
        c="${c#\#}"
        if [[ ! "$c" =~ ^[0-9a-fA-F]{6}$ ]]; then
            echo "Invalid hex color: '$c' (expected 6 hex digits like ff00aa)" >&2
            exit 1
        fi
        R+=($((16#${c:0:2})))
        G+=($((16#${c:2:2})))
        B+=($((16#${c:4:2})))
    done
}

stop_alexa_leds() {
    adb -s "$SERIAL" shell stop ledcontroller >/dev/null
}

send_frame() {
    adb -s "$SERIAL" shell "echo $1 > $FRAME_PATH"
}

stream_frames() {
    adb -s "$SERIAL" shell -T "while IFS= read -r f; do echo \"\$f\" > $FRAME_PATH; done"
}

build_ring_frame() {
    local phase=$1 n=${#R[@]} frame="" i pos scaled idx next t r g b hex
    for ((i = 0; i < 12; i++)); do
        pos=$(( (i * 10 - phase + 120) % 120 ))
        scaled=$(( pos * n ))
        idx=$(( scaled / 120 ))
        next=$(( (idx + 1) % n ))
        t=$(( scaled % 120 ))
        r=$(( ((R[idx] * (120 - t) + R[next] * t) / 120) * BRIGHT / 100 ))
        g=$(( ((G[idx] * (120 - t) + G[next] * t) / 120) * BRIGHT / 100 ))
        b=$(( ((B[idx] * (120 - t) + B[next] * t) / 120) * BRIGHT / 100 ))
        printf -v hex '%02x%02x%02x' "$r" "$g" "$b"
        frame+="$hex"
    done
    printf '%s\n' "$frame"
}

run_spin() {
    local phase=0
    trap 'exit 0' INT TERM PIPE
    while true; do
        build_ring_frame "$phase"
        phase=$(( (phase + STEP) % 120 ))
        sleep "$DELAY"
    done
}

run_breathe() {
    local phase=0 u w r g b hex
    trap 'exit 0' INT TERM PIPE
    while true; do
        if (( phase <= 60 )); then u=$phase; else u=$((120 - phase)); fi
        # Smoothstep ease-in-out curve scaled 0..1000
        w=$(( (u * u * (180 - 2 * u)) / 216 ))
        r=$(( ((R[0] * (1000 - w) + R[1] * w) / 1000) * BRIGHT / 100 ))
        g=$(( ((G[0] * (1000 - w) + G[1] * w) / 1000) * BRIGHT / 100 ))
        b=$(( ((B[0] * (1000 - w) + B[1] * w) / 1000) * BRIGHT / 100 ))
        printf -v hex '%02x%02x%02x' "$r" "$g" "$b"
        printf '%s%s%s%s%s%s%s%s%s%s%s%s\n' \
            "$hex" "$hex" "$hex" "$hex" "$hex" "$hex" \
            "$hex" "$hex" "$hex" "$hex" "$hex" "$hex"
        phase=$(( (phase + STEP) % 120 ))
        sleep "$DELAY"
    done
}

case "$CMD" in
    solid)
        [[ $# -eq 1 ]] || usage
        parse_colors "$1"
        stop_alexa_leds
        send_frame "$(build_ring_frame 0)"
        ;;
    gradient)
        [[ $# -ge 2 ]] || usage
        parse_colors "$@"
        stop_alexa_leds
        send_frame "$(build_ring_frame 0)"
        ;;
    spin)
        [[ $# -ge 2 ]] || usage
        parse_colors "$@"
        stop_alexa_leds
        echo "Spinning gradient (Ctrl+C to stop)..."
        run_spin | stream_frames
        ;;
    rainbow)
        parse_colors ff0000 ffff00 00ff00 00ffff 0000ff ff00ff
        stop_alexa_leds
        echo "Spinning rainbow (Ctrl+C to stop)..."
        run_spin | stream_frames
        ;;
    breathe)
        [[ $# -eq 1 || $# -eq 2 ]] || usage
        if [[ $# -eq 1 ]]; then parse_colors 000000 "$1"; else parse_colors "$1" "$2"; fi
        stop_alexa_leds
        echo "Breathing (Ctrl+C to stop)..."
        run_breathe | stream_frames
        ;;
    off)
        stop_alexa_leds
        send_frame "000000000000000000000000000000000000000000000000000000000000000000000000"
        ;;
    restore)
        adb -s "$SERIAL" shell start ledcontroller
        ;;
    *)
        usage
        ;;
esac
