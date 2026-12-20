#!/usr/bin/env bash
set -u
BASE="http://192.168.0.198:8080"
PARGS="--ignore-player=kdeconnect"
VIS_PID=""

stop_vis() {
  if [ -n "$VIS_PID" ] && kill -0 "$VIS_PID" 2>/dev/null; then
    kill "$VIS_PID" 2>/dev/null || true
    wait "$VIS_PID" 2>/dev/null || true
  fi
  VIS_PID=""
}

listen_music_events() {
  while true; do
    curl -sN "$BASE/api/music/events" | while IFS= read -r line; do
      case "$line" in
        "data: prev")
          playerctl $PARGS previous >/dev/null 2>&1 || true
          ;;
        "data: next")
          playerctl $PARGS next >/dev/null 2>&1 || true
          ;;
        "data: vol_up")
          wpctl set-volume -l 1.0 @DEFAULT_AUDIO_SINK@ 5%+ >/dev/null 2>&1 || true
          ;;
        "data: vol_down")
          wpctl set-volume @DEFAULT_AUDIO_SINK@ 5%- >/dev/null 2>&1 || true
          ;;
      esac
    done
    sleep 2
  done
}

listen_music_events &
EVT_PID=$!
trap 'stop_vis; kill $EVT_PID 2>/dev/null || true' EXIT

read -r _ u1 n1 s1 i1 w1 q1 sq1 _ < /proc/stat
prev_total=$((u1 + n1 + s1 + i1 + w1 + q1 + sq1))
prev_idle=$((i1 + w1))
last_art=""
art_colors="[]"

while true; do
  sleep 1
  read -r _ u2 n2 s2 i2 w2 q2 sq2 _ < /proc/stat
  total=$((u2 + n2 + s2 + i2 + w2 + q2 + sq2))
  idle=$((i2 + w2))
  dt=$((total - prev_total))
  di=$((idle - prev_idle))
  prev_total=$total
  prev_idle=$idle
  cpu=0
  if [ "$dt" -gt 0 ]; then
    cpu=$(awk "BEGIN{printf \"%.1f\", (1 - $di / $dt) * 100}")
  fi

  ram=$(awk '/MemTotal:/{t=$2} /MemAvailable:/{a=$2} END{if(t>0) printf "%.1f", (t-a)/t*100; else print 0}' /proc/meminfo)

  temp_raw=0
  for z in /sys/class/thermal/thermal_zone*; do
    if [ "$(cat "$z/type" 2>/dev/null)" = "x86_pkg_temp" ]; then
      temp_raw=$(cat "$z/temp" 2>/dev/null || echo 0)
      break
    fi
  done
  temp_c=$(awk "BEGIN{printf \"%.1f\", $temp_raw / 1000}")

  m_pos=0
  m_len=0
  m_play=false
  m_status=$(playerctl $PARGS status 2>/dev/null || echo "")
  if [ "$m_status" = "Playing" ]; then
    m_play=true
  fi
  if [ -n "$m_status" ]; then
    m_pos=$(playerctl $PARGS position 2>/dev/null || echo 0)
    len_us=$(playerctl $PARGS metadata mpris:length 2>/dev/null || echo 0)
    if [ "${len_us:-0}" -gt 0 ] 2>/dev/null; then
      m_len=$(awk "BEGIN{printf \"%.2f\", $len_us / 1000000}")
    fi
    art_url=$(playerctl $PARGS metadata mpris:artUrl 2>/dev/null || echo "")
    if [ -n "$art_url" ] && [ "$art_url" != "$last_art" ]; then
      last_art="$art_url"
      art_colors=$(python3 /home/wolly/.local/bin/extract_art_colors.py "$art_url" 2>/dev/null || echo "[]")
    fi
  fi

  resp=$(curl -s --max-time 1 -X POST "$BASE/api/host-stats" -H 'Content-Type: application/json' \
    -d "{\"temp_c\":$temp_c,\"cpu\":$cpu,\"ram\":$ram,\"music_pos\":${m_pos:-0},\"music_len\":${m_len:-0},\"music_playing\":$m_play,\"music_colors\":$art_colors}" 2>/dev/null || true)

  if echo "$resp" | grep -q '"mode":"visualizer"'; then
    if [ -z "$VIS_PID" ] || ! kill -0 "$VIS_PID" 2>/dev/null; then
      python3 /home/wolly/.local/bin/echo-audio-vis.py 192.168.0.198 8081 >/dev/null 2>&1 &
      VIS_PID=$!
    fi
  else
    stop_vis
  fi
done
