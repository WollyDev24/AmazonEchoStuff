# AmazonEchoStuff

Custom LED daemon, Web UI, native Linux desktop app (**OpenEcho**), and host telemetry/media scripts for a rooted **2nd Gen Amazon Echo Dot (`biscuit`)** running Fire OS 6 (ARMv7, SELinux `Enforcing`).

## Structure

- **`echo-webui/`** — Static ARMv7 Go daemon (`main.go`) running on port `8080` on the Echo Dot:
  - **16+ LED Ring Modes & Smooth Procedural Animations:** `solid`, `per-led`, `gradient`, `spin`, `comet`, `sparkle`, `aurora`, `fire`, `pulse`, `police`, `kitt`, `plasma`, `meteor` (Twin Orbit), `ripple`, `breathe`, `rainbow`, `monitor` (Laptop Temp/CPU/RAM), `music` (MPRIS progress + album art colors).
  - **Layer 0 Coexistence (`zzz_rainbow.animation`):** Flicker-free custom idle rings that yield automatically to Fire OS Volume (Layer 5) and Alexa (Layer 4).
  - **Full Persistence:** Atomically saves ring state and system theme to `/data/local/tmp/echo-webui-state.json` across refreshes and reboots.
  - **System Colors & Animation Browser:** Recolor native Volume, Alexa, and Boot animations in `/system/etc/led-resources/`, browse/edit/preview all 265 `.animation` files, and restore untouched originals from `/data/local/tmp/led-resources-orig/`.
  - **Live SSE Ring Stream (`/api/led/stream`):** Real-time 12-LED frame streaming to both the Web UI and OpenEcho desktop app.
  - **Physical Button Proxy (`/dev/uinput`):**
    - Normal mode: `1x` Alexa = wake Alexa, `2x` Alexa = **Music Mode**, `Hold (500ms)` Alexa = **Laptop Monitor Mode**.
    - Music mode: Alexa = Next track, Mute = Prev track, Volume +/- = Laptop volume ±5%, `2x` or `Hold` Alexa = exit back to normal ring.

- **`desktop-app/`** — Native **PySide6** desktop app (**OpenEcho**) with an OpenLogi-inspired 3-pane UI, custom-painted Echo Dot graphic with live 12-LED ring, and full control over LED modes, System Colors, all 265 animations, and device services.

- **`host-scripts/`** — Linux laptop scripts:
  - `echo-host-stats.sh`: Pushes CPU package temp, CPU%, RAM%, and `playerctl` (`--ignore-player=kdeconnect`) progress/album art colors to `/api/host-stats`, and listens to `/api/music/events` SSE for `prev`/`next`/`vol_up`/`vol_down`.
  - `extract_art_colors.py`: Extracts top vibrant colors from `mpris:artUrl` using Pillow.
  - `echo-host-stats.service`: `systemd --user` unit for automatic background telemetry.
  - `echo-led.sh`: Legacy shell LED helper.

## Build & Deploy (`echo-webui`)

```bash
cd echo-webui
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -ldflags="-s -w" -o echo-webui .

adb -s 192.168.0.198:5555 push echo-webui /data/local/tmp/echo-webui.new
adb -s 192.168.0.198:5555 shell '
  stop echo_webui &&
  mount -o rw,remount / &&
  mv /data/local/tmp/echo-webui.new /system/bin/echo-webui &&
  chmod 755 /system/bin/echo-webui &&
  chown root:shell /system/bin/echo-webui &&
  chcon u:object_r:system_file:s0 /system/bin/echo-webui &&
  sync &&
  mount -o ro,remount / &&
  start echo_webui
'
```

## Desktop App & Host Telemetry

```bash
# Run OpenEcho (requires PySide6)
python3 desktop-app/echo_control.py

# Install systemd user service for laptop stats + music controls
mkdir -p ~/.local/bin ~/.config/systemd/user
cp host-scripts/echo-host-stats.sh host-scripts/extract_art_colors.py ~/.local/bin/
chmod +x ~/.local/bin/echo-host-stats.sh ~/.local/bin/extract_art_colors.py
cp host-scripts/echo-host-stats.service ~/.config/systemd/user/
systemctl --user daemon-reload
systemctl --user enable --now echo-host-stats.service
```
