package main

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	framePath = "/sys/bus/i2c/devices/0-003f/frame"
	luxPath   = "/sys/bus/iio/devices/iio:device0/calibrated_lux"
	statePath = "/data/local/tmp/echo-webui-state.json"
	origDir   = "/data/local/tmp/led-resources-orig"
	ledResDir = "/system/etc/led-resources"
)

type SystemTheme struct {
	Volume       string `json:"volume"`
	AlexaPrimary string `json:"alexa_primary"`
	AlexaSecond  string `json:"alexa_secondary"`
	BootPrimary  string `json:"boot_primary"`
	BootSecond   string `json:"boot_secondary"`
}

type SavedRingConfig struct {
	Mode    string   `json:"mode"`
	Colors  []string `json:"colors"`
	Bright  int      `json:"bright"`
	Speed   int      `json:"speed"`
	Coexist bool     `json:"coexist"`
}

type HostStats struct {
	TempC        float64  `json:"temp_c"`
	CPU          float64  `json:"cpu"`
	RAM          float64  `json:"ram"`
	MusicPos     float64  `json:"music_pos"`
	MusicLen     float64  `json:"music_len"`
	MusicPlaying bool     `json:"music_playing"`
	MusicTitle   string   `json:"music_title"`
	MusicColors  []string `json:"music_colors,omitempty"`
	UpdatedAt    int64    `json:"updated_at"`
}

type UserPreset struct {
	Name   string   `json:"name"`
	Mode   string   `json:"mode"`
	Colors []string `json:"colors"`
	Bright int      `json:"bright"`
	Speed  int      `json:"speed"`
}

type SavedState struct {
	Mode        string           `json:"mode"`
	Colors      []string         `json:"colors"`
	SolidColor  string           `json:"solid_color"`
	Bright      int              `json:"bright"`
	Speed       int              `json:"speed"`
	Coexist     bool             `json:"coexist"`
	SavedConfig *SavedRingConfig `json:"saved_config,omitempty"`
	Presets     []UserPreset     `json:"presets,omitempty"`
	SystemTheme SystemTheme      `json:"system_theme"`
}

var defaultTheme = SystemTheme{
	Volume:       "#ffffff",
	AlexaPrimary: "#0099ff",
	AlexaSecond:  "#2299ff",
	BootPrimary:  "#0033ff",
	BootSecond:   "#00ffff",
}

var (
	mu          sync.Mutex
	frameMu     sync.RWMutex
	curFrame    = strings.Repeat("000000", 12)
	coexistAnim  parsedAnim
	hostStats    HostStats
	musicActionQ = make(chan string, 16)
	ev1Fd        atomic.Uintptr
	ev2Fd        atomic.Uintptr
	uinputFile   *os.File
	uinputMu     sync.Mutex
	visLevels    [12]float64
	visLastAt    atomic.Int64
	stopCh       chan struct{}
	curState = SavedState{
		Mode:        "alexa",
		Colors:      []string{"#ff00aa", "#00e5ff", "#7b2cbf"},
		SolidColor:  "#ff00aa",
		Bright:      80,
		Speed:       35,
		Coexist:     true,
		SystemTheme: defaultTheme,
	}
	patternRe = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
)

type ledReq struct {
	Mode      string   `json:"mode"`
	Colors    []string `json:"colors"`
	Bright    int      `json:"bright"`
	Speed     int      `json:"speed"`
	Coexist   *bool    `json:"coexist,omitempty"`
	SkipWrite bool     `json:"-"`
}

type svcReq struct {
	Service string `json:"service"`
	Action  string `json:"action"`
}

type previewReq struct {
	Pattern string `json:"pattern"`
}

func writeFrame(hex72 string) error {
	frameMu.Lock()
	curFrame = hex72
	frameMu.Unlock()
	f, err := os.OpenFile(framePath, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(hex72 + "\n")
	return err
}

func getLiveFrameHex() string {
	mu.Lock()
	mode := curState.Mode
	mu.Unlock()
	if mode == "alexa" {
		if b, err := os.ReadFile(framePath); err == nil {
			s := strings.TrimSpace(string(b))
			if len(s) >= 72 {
				return s[:72]
			}
		}
	}
	frameMu.RLock()
	f := curFrame
	frameMu.RUnlock()
	if len(f) < 72 {
		return strings.Repeat("000000", 12)
	}
	return f[:72]
}

func frameToColors(hex72 string) []string {
	cols := make([]string, 12)
	for i := 0; i < 12; i++ {
		start := i * 6
		if start+6 <= len(hex72) {
			cols[i] = "#" + hex72[start:start+6]
		} else {
			cols[i] = "#000000"
		}
	}
	return cols
}

func buildMonitorFrame(bright, tick int) string {
	frameMu.RLock()
	hs := hostStats
	frameMu.RUnlock()

	var leds [12][3]int
	stale := hs.UpdatedAt == 0 || (time.Now().Unix()-hs.UpdatedAt) > 15
	if stale {
		pulse := 0.25 + 0.35*(1.0+math.Sin(float64(tick)*0.5))/2.0
		v := int(math.Round(255.0 * pulse * float64(bright) / 100.0))
		leds[0] = [3]int{v, v / 2, 0}
		leds[6] = [3]int{v, v / 2, 0}
	} else {
		// Left side (LEDs 6..11, bottom-left to top-left): Laptop Temp (35C..95C)
		tNorm := (hs.TempC - 35.0) / 60.0
		if tNorm < 0.05 {
			tNorm = 0.05
		} else if tNorm > 1.0 {
			tNorm = 1.0
		}
		var tCol [3]int
		if hs.TempC < 55 {
			tCol = [3]int{0, 220, 255}
		} else if hs.TempC < 72 {
			tCol = [3]int{0, 255, 100}
		} else if hs.TempC < 84 {
			tCol = [3]int{255, 170, 0}
		} else {
			tCol = [3]int{255, 20, 20}
		}
		litT := tNorm * 6.0
		for k := 0; k < 6; k++ {
			lvl := litT - float64(k)
			if lvl > 1.0 {
				lvl = 1.0
			} else if lvl < 0.08 {
				lvl = 0.08
			}
			leds[6+k] = [3]int{
				int(math.Round(float64(tCol[0]) * lvl * float64(bright) / 100.0)),
				int(math.Round(float64(tCol[1]) * lvl * float64(bright) / 100.0)),
				int(math.Round(float64(tCol[2]) * lvl * float64(bright) / 100.0)),
			}
		}

		// Right-top (LEDs 0, 1, 2): CPU % (0..100%)
		cNorm := hs.CPU / 100.0
		if cNorm < 0.05 {
			cNorm = 0.05
		} else if cNorm > 1.0 {
			cNorm = 1.0
		}
		litC := cNorm * 3.0
		for k := 0; k < 3; k++ {
			lvl := litC - float64(k)
			if lvl > 1.0 {
				lvl = 1.0
			} else if lvl < 0.08 {
				lvl = 0.08
			}
			cCol := [3]int{0, 229, 255}
			if hs.CPU >= 75 {
				cCol = [3]int{255, 0, 170}
			}
			leds[k] = [3]int{
				int(math.Round(float64(cCol[0]) * lvl * float64(bright) / 100.0)),
				int(math.Round(float64(cCol[1]) * lvl * float64(bright) / 100.0)),
				int(math.Round(float64(cCol[2]) * lvl * float64(bright) / 100.0)),
			}
		}

		// Right-bottom (LEDs 5, 4, 3): RAM % (0..100%)
		rNorm := hs.RAM / 100.0
		if rNorm < 0.05 {
			rNorm = 0.05
		} else if rNorm > 1.0 {
			rNorm = 1.0
		}
		litR := rNorm * 3.0
		for k := 0; k < 3; k++ {
			lvl := litR - float64(k)
			if lvl > 1.0 {
				lvl = 1.0
			} else if lvl < 0.08 {
				lvl = 0.08
			}
			rCol := [3]int{0, 255, 135}
			if hs.RAM >= 80 {
				rCol = [3]int{255, 159, 28}
			}
			leds[5-k] = [3]int{
				int(math.Round(float64(rCol[0]) * lvl * float64(bright) / 100.0)),
				int(math.Round(float64(rCol[1]) * lvl * float64(bright) / 100.0)),
				int(math.Round(float64(rCol[2]) * lvl * float64(bright) / 100.0)),
			}
		}
	}

	var sb strings.Builder
	for i := 0; i < 12; i++ {
		fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(leds[i][0]), clampByte(leds[i][1]), clampByte(leds[i][2]))
	}
	return sb.String()
}

func buildMusicFrame(bright, tick int) string {
	frameMu.RLock()
	hs := hostStats
	frameMu.RUnlock()

	var leds [12][3]int
	stale := hs.UpdatedAt == 0 || (time.Now().Unix()-hs.UpdatedAt) > 15
	if stale || hs.MusicLen <= 0 {
		pulse := 0.2 + 0.35*(1.0+math.Sin(float64(tick)*0.45))/2.0
		v := int(math.Round(255.0 * pulse * float64(bright) / 100.0))
		for i := 0; i < 12; i++ {
			leds[i] = [3]int{v / 3, v / 2, v}
		}
	} else {
		var artCols [][3]int
		if len(hs.MusicColors) > 0 {
			if parsed, err := parseColors(hs.MusicColors); err == nil {
				artCols = parsed
			}
		}
		pct := hs.MusicPos / hs.MusicLen
		if pct < 0 {
			pct = 0
		} else if pct > 1 {
			pct = 1
		}
		lit := pct * 12.0
		for i := 0; i < 12; i++ {
			lvl := lit - float64(i)
			if lvl > 1.0 {
				lvl = 1.0
			} else if lvl < 0.08 {
				lvl = 0.08
			}
			var col [3]int
			if len(artCols) > 0 {
				pos := float64(i) / 12.0 * float64(len(artCols))
				idx := int(pos) % len(artCols)
				next := (idx + 1) % len(artCols)
				t := pos - math.Floor(pos)
				col = [3]int{
					int(math.Round(float64(artCols[idx][0])*(1-t) + float64(artCols[next][0])*t)),
					int(math.Round(float64(artCols[idx][1])*(1-t) + float64(artCols[next][1])*t)),
					int(math.Round(float64(artCols[idx][2])*(1-t) + float64(artCols[next][2])*t)),
				}
				if hs.MusicPlaying && lvl > 0.08 && lvl < 1.0 {
					col = [3]int{255, 255, 255}
				} else if !hs.MusicPlaying {
					lvl *= 0.55 + 0.25*math.Sin(float64(tick)*0.4)
				}
			} else if hs.MusicPlaying {
				if lvl > 0.08 && lvl < 1.0 {
					col = [3]int{255, 255, 255}
				} else {
					col = [3]int{0, 229, 255}
				}
			} else {
				col = [3]int{255, 165, 0}
				lvl *= 0.55 + 0.25*math.Sin(float64(tick)*0.4)
			}
			leds[i] = [3]int{
				int(math.Round(float64(col[0]) * lvl * float64(bright) / 100.0)),
				int(math.Round(float64(col[1]) * lvl * float64(bright) / 100.0)),
				int(math.Round(float64(col[2]) * lvl * float64(bright) / 100.0)),
			}
		}
	}

	var sb strings.Builder
	for i := 0; i < 12; i++ {
		fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(leds[i][0]), clampByte(leds[i][1]), clampByte(leds[i][2]))
	}
	return sb.String()
}

func toggleSpecialMode(targetMode string) {
	mu.Lock()
	defer mu.Unlock()
	cur := curState.Mode
	if cur != targetMode {
		if cur != "monitor" && cur != "music" && cur != "visualizer" {
			curState.SavedConfig = &SavedRingConfig{
				Mode:    curState.Mode,
				Colors:  append([]string(nil), curState.Colors...),
				Bright:  curState.Bright,
				Speed:   curState.Speed,
				Coexist: curState.Coexist,
			}
		}
		_ = applyLEDLocked(ledReq{
			Mode:   targetMode,
			Colors: curState.Colors,
			Bright: curState.Bright,
			Speed:  curState.Speed,
		}, true)
	} else {
		sc := curState.SavedConfig
		curState.SavedConfig = nil
		if sc != nil && sc.Mode != "" && sc.Mode != "monitor" && sc.Mode != "music" && sc.Mode != "visualizer" {
			co := sc.Coexist
			_ = applyLEDLocked(ledReq{
				Mode:      sc.Mode,
				Colors:    sc.Colors,
				Bright:    sc.Bright,
				Speed:     sc.Speed,
				Coexist:   &co,
				SkipWrite: true,
			}, true)
		} else {
			_ = applyLEDLocked(ledReq{Mode: "alexa"}, true)
		}
	}
}

func queueMusicAction(act string) {
	select {
	case musicActionQ <- act:
	default:
	}
}

func watchButtons() {
	type inputEvent struct {
		Sec   uint32
		Usec  uint32
		Type  uint16
		Code  uint16
		Value int32
	}

	var btnMu sync.Mutex
	var lastVolDown time.Time
	var lastVolPress time.Time
	var volDownCount int
	var volDownTimer *time.Timer

	triggerVolDown := func() {
		btnMu.Lock()
		if time.Since(lastVolPress) < 160*time.Millisecond {
			btnMu.Unlock()
			return
		}
		lastVolPress = time.Now()
		volDownCount++
		if volDownCount == 1 {
			if volDownTimer != nil {
				volDownTimer.Stop()
			}
			volDownTimer = time.AfterFunc(450*time.Millisecond, func() {
				btnMu.Lock()
				volDownCount = 0
				btnMu.Unlock()
			})
			btnMu.Unlock()
		} else if volDownCount >= 2 {
			volDownCount = 0
			if volDownTimer != nil {
				volDownTimer.Stop()
				volDownTimer = nil
			}
			btnMu.Unlock()
			toggleSpecialMode("visualizer")
			return
		}
	}

	handleKey := func(code uint16) {
		if code == 114 { // KEY_VOLUMEDOWN
			triggerVolDown()
		}
		mu.Lock()
		isMusic := (curState.Mode == "music")
		mu.Unlock()
		if !isMusic {
			return
		}
		switch code {
		case 138: // KEY_HELP (Alexa Action button)
			queueMusicAction("next")
		case 114: // KEY_VOLUMEDOWN
			btnMu.Lock()
			if time.Since(lastVolDown) > 150*time.Millisecond {
				lastVolDown = time.Now()
				queueMusicAction("vol_down")
			}
			btnMu.Unlock()
		case 115: // KEY_VOLUMEUP
			queueMusicAction("vol_up")
		}
	}

	// Watch event2 for volume keys
	go func() {
		for {
			f, err := os.Open("/dev/input/event2")
			if err != nil {
				time.Sleep(2 * time.Second)
				continue
			}
			ev2Fd.Store(f.Fd())
			mu.Lock()
			if curState.Mode == "music" {
				setInputGrab(true)
			}
			mu.Unlock()
			var ev inputEvent
			for {
				if err := binary.Read(f, binary.LittleEndian, &ev); err != nil {
					break
				}
				if ev.Type == 1 && ev.Value == 1 {
					handleKey(ev.Code)
				}
			}
			ev2Fd.Store(0)
			f.Close()
			time.Sleep(time.Second)
		}
	}()

	initUinput()

	// Watch event1 for KEY_HELP (Alexa Action: long press = monitor/exit, double click = music, single click = next or forward Alexa) + KEY_MUTE/KEY_VOLUMEDOWN
	for {
		f, err := os.Open("/dev/input/event1")
		if err != nil {
			time.Sleep(2 * time.Second)
			continue
		}
		ev1Fd.Store(f.Fd())
		uinputMu.Lock()
		hasUinput := (uinputFile != nil)
		uinputMu.Unlock()
		if hasUinput {
			_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), 0x40044590, 1) // Grab event1 so Alexa Action never wakes prematurely
		}
		var longTimer *time.Timer
		var clickTimer *time.Timer
		var pressed bool
		var longFired bool
		var clickCount int
		var ev inputEvent

		for {
			if err := binary.Read(f, binary.LittleEndian, &ev); err != nil {
				break
			}
			if ev.Type != 1 {
				if hasUinput && ev.Type == 0 {
					mu.Lock()
					isMusic := (curState.Mode == "music")
					mu.Unlock()
					if !isMusic {
						emitUinputEvent(0, 0, 0)
					}
				}
				continue
			}
			if ev.Code == 138 { // KEY_HELP (Alexa Action button)
				if ev.Value == 1 && !pressed {
					pressed = true
					longFired = false
					if longTimer != nil {
						longTimer.Stop()
					}
					longTimer = time.AfterFunc(500*time.Millisecond, func() {
						btnMu.Lock()
						longFired = true
						clickCount = 0
						if clickTimer != nil {
							clickTimer.Stop()
						}
						btnMu.Unlock()
						mu.Lock()
						curM := curState.Mode
						mu.Unlock()
						if curM == "music" || curM == "visualizer" {
							toggleSpecialMode(curM)
						} else {
							toggleSpecialMode("monitor")
						}
					})
				} else if ev.Value == 0 && pressed {
					pressed = false
					if longTimer != nil {
						longTimer.Stop()
						longTimer = nil
					}
					btnMu.Lock()
					if !longFired {
						clickCount++
						if clickCount == 1 {
							if clickTimer != nil {
								clickTimer.Stop()
							}
							clickTimer = time.AfterFunc(450*time.Millisecond, func() {
								btnMu.Lock()
								c := clickCount
								clickCount = 0
								btnMu.Unlock()
								if c == 1 {
									mu.Lock()
									isMusic := (curState.Mode == "music")
									mu.Unlock()
									if isMusic {
										queueMusicAction("next")
									} else if hasUinput {
										emitUinputKeyTap(138)
									}
								}
							})
						} else if clickCount >= 2 {
							clickCount = 0
							if clickTimer != nil {
								clickTimer.Stop()
								clickTimer = nil
							}
							btnMu.Unlock()
							toggleSpecialMode("music")
							continue
						}
					}
					btnMu.Unlock()
				}
			} else {
				mu.Lock()
				isMusic := (curState.Mode == "music")
				mu.Unlock()
				if isMusic {
					if ev.Value == 1 {
						if ev.Code == 113 {
							queueMusicAction("prev")
						} else {
							handleKey(ev.Code)
						}
					}
				} else {
					if ev.Value == 1 && ev.Code == 114 {
						triggerVolDown()
					}
					if hasUinput {
						emitUinputEvent(ev.Type, ev.Code, ev.Value)
					}
				}
			}
		}
		ev1Fd.Store(0)
		f.Close()
		time.Sleep(time.Second)
	}
}

func handleMusicEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	_, _ = fmt.Fprint(w, ": ready\n\n")
	flusher.Flush()

	ping := time.NewTicker(10 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case act := <-musicActionQ:
			_, _ = fmt.Fprintf(w, "data: %s\n\n", act)
			flusher.Flush()
		case <-ping.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}

func handleHostStats(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		frameMu.RLock()
		hs := hostStats
		frameMu.RUnlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(hs)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "GET or POST only", http.StatusMethodNotAllowed)
		return
	}
	var req HostStats
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.UpdatedAt = time.Now().Unix()
	frameMu.Lock()
	hostStats = req
	frameMu.Unlock()
	mu.Lock()
	mode := curState.Mode
	mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "mode": mode})
}

func startVisualizerUDP() {
	addr, err := net.ResolveUDPAddr("udp", ":8081")
	if err != nil {
		return
	}
	conn, err := net.ListenUDP("udp", addr)
	if err != nil {
		return
	}
	buf := make([]byte, 256)
	for {
		n, _, err := conn.ReadFromUDP(buf)
		if err != nil {
			continue
		}
		if n >= 12 {
			frameMu.Lock()
			for i := 0; i < 12; i++ {
				visLevels[i] = float64(buf[i]) / 255.0
			}
			frameMu.Unlock()
			visLastAt.Store(time.Now().Unix())
		}
	}
}

func buildVisualizerFrame(cols [][3]int, bright, tick int) string {
	frameMu.RLock()
	lvls := visLevels
	mc := hostStats.MusicColors
	frameMu.RUnlock()

	if len(mc) > 0 {
		if parsed, err := parseColors(mc); err == nil {
			cols = parsed
		}
	}
	if len(cols) == 0 {
		cols = [][3]int{{0, 229, 255}, {255, 0, 170}}
	}

	stale := (time.Now().Unix() - visLastAt.Load()) > 3
	var sb strings.Builder
	for i := 0; i < 12; i++ {
		v := lvls[i]
		if stale {
			v = 0.08 + 0.08*math.Sin(float64(tick)*0.15+float64(i)*0.5)
		}
		if v < 0.04 {
			v = 0.04
		} else if v > 1.0 {
			v = 1.0
		}
		pos := float64(i) / 12.0 * float64(len(cols))
		idx := int(pos) % len(cols)
		next := (idx + 1) % len(cols)
		t := pos - math.Floor(pos)
		r := (float64(cols[idx][0])*(1-t) + float64(cols[next][0])*t) * v * float64(bright) / 100.0
		g := (float64(cols[idx][1])*(1-t) + float64(cols[next][1])*t) * v * float64(bright) / 100.0
		b := (float64(cols[idx][2])*(1-t) + float64(cols[next][2])*t) * v * float64(bright) / 100.0
		fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(int(math.Round(r))), clampByte(int(math.Round(g))), clampByte(int(math.Round(b))))
	}
	return sb.String()
}

func handleLEDStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	sendCols := func(cols []string) {
		b, _ := json.Marshal(cols)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		flusher.Flush()
	}

	lastHex := getLiveFrameHex()
	sendCols(frameToColors(lastHex))
	lastSent := time.Now()
	coIdx := 0

	ticker := time.NewTicker(55 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
			mu.Lock()
			co := curState.Coexist && curState.Mode != "alexa" && curState.Mode != "off"
			mu.Unlock()
			if co {
				frameMu.RLock()
				frList := coexistAnim.Frames
				loopIdx := coexistAnim.LoopIndex
				frameMu.RUnlock()
				if len(frList) > 0 {
					if coIdx >= len(frList) {
						if loopIdx >= 0 && loopIdx < len(frList) {
							coIdx = loopIdx
						} else {
							coIdx = 0
						}
					}
					sendCols(frList[coIdx].LEDs)
					coIdx++
					lastSent = time.Now()
					continue
				}
			}
			h := getLiveFrameHex()
			if h != lastHex {
				lastHex = h
				lastSent = time.Now()
				sendCols(frameToColors(h))
			} else if time.Since(lastSent) >= 2*time.Second {
				lastSent = time.Now()
				_, _ = fmt.Fprint(w, ": ping\n\n")
				flusher.Flush()
			}
		}
	}
}

func clampByte(v int) int {
	if v < 0 {
		return 0
	}
	if v > 255 {
		return 255
	}
	return v
}

func clamp4(v int) int {
	if v < 0 {
		return 0
	}
	if v > 15 {
		return 15
	}
	return v
}

func parseOneColor(raw string) ([3]int, error) {
	c := strings.TrimPrefix(strings.TrimSpace(raw), "#")
	if len(c) != 6 {
		return [3]int{}, fmt.Errorf("invalid color: %s", raw)
	}
	r, e1 := strconv.ParseUint(c[0:2], 16, 8)
	g, e2 := strconv.ParseUint(c[2:4], 16, 8)
	b, e3 := strconv.ParseUint(c[4:6], 16, 8)
	if e1 != nil || e2 != nil || e3 != nil {
		return [3]int{}, fmt.Errorf("invalid hex: %s", raw)
	}
	return [3]int{int(r), int(g), int(b)}, nil
}

func normalizeHex(raw string) (string, error) {
	rgb, err := parseOneColor(raw)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("#%02x%02x%02x", rgb[0], rgb[1], rgb[2]), nil
}

func parseColors(list []string) ([][3]int, error) {
	out := make([][3]int, 0, len(list))
	for _, raw := range list {
		rgb, err := parseOneColor(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, rgb)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no colors provided")
	}
	return out, nil
}

func buildRingFrame(colors [][3]int, phase float64, bright int) string {
	var sb strings.Builder
	n := len(colors)
	for i := 0; i < 12; i++ {
		pos := math.Mod(float64(i)/12.0-phase, 1.0)
		if pos < 0 {
			pos += 1.0
		}
		scaled := pos * float64(n)
		idx := int(scaled) % n
		next := (idx + 1) % n
		t := scaled - math.Floor(scaled)
		r := int(math.Round((float64(colors[idx][0])*(1-t) + float64(colors[next][0])*t) * float64(bright) / 100.0))
		g := int(math.Round((float64(colors[idx][1])*(1-t) + float64(colors[next][1])*t) * float64(bright) / 100.0))
		b := int(math.Round((float64(colors[idx][2])*(1-t) + float64(colors[next][2])*t) * float64(bright) / 100.0))
		fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
	}
	return sb.String()
}

func buildExactFrame(colors [][3]int, bright int) string {
	var sb strings.Builder
	n := len(colors)
	for i := 0; i < 12; i++ {
		c := colors[i%n]
		r := int(math.Round(float64(c[0]) * float64(bright) / 100.0))
		g := int(math.Round(float64(c[1]) * float64(bright) / 100.0))
		b := int(math.Round(float64(c[2]) * float64(bright) / 100.0))
		fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
	}
	return sb.String()
}

func stopAnimLocked() {
	if stopCh != nil {
		close(stopCh)
		stopCh = nil
	}
}

func runCmd(name string, args ...string) string {
	out, _ := exec.Command(name, args...).CombinedOutput()
	return strings.TrimSpace(string(out))
}

func ensureFirewall(port string) {
	if exec.Command("iptables", "-C", "INPUT", "-p", "tcp", "--dport", port, "-j", "ACCEPT").Run() != nil {
		_ = exec.Command("iptables", "-I", "INPUT", "-p", "tcp", "--dport", port, "-j", "ACCEPT").Run()
	}
	if exec.Command("iptables", "-C", "INPUT", "-p", "udp", "--dport", "8081", "-j", "ACCEPT").Run() != nil {
		_ = exec.Command("iptables", "-I", "INPUT", "-p", "udp", "--dport", "8081", "-j", "ACCEPT").Run()
	}
}

func saveStateLocked() error {
	data, err := json.MarshalIndent(curState, "", "  ")
	if err != nil {
		return err
	}
	tmp := statePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmp, statePath)
}

func loadState() {
	data, err := os.ReadFile(statePath)
	if err != nil {
		return
	}
	var loaded struct {
		Mode        string           `json:"mode"`
		Colors      []string         `json:"colors"`
		SolidColor  string           `json:"solid_color"`
		Bright      int              `json:"bright"`
		Speed       int              `json:"speed"`
		Coexist     *bool            `json:"coexist"`
		SavedConfig *SavedRingConfig `json:"saved_config,omitempty"`
		Presets     []UserPreset     `json:"presets,omitempty"`
		SystemTheme SystemTheme      `json:"system_theme"`
	}
	if err := json.Unmarshal(data, &loaded); err != nil {
		return
	}
	if loaded.Mode != "" {
		curState.Mode = loaded.Mode
	}
	if len(loaded.Colors) > 0 {
		curState.Colors = loaded.Colors
	}
	if loaded.SolidColor != "" {
		curState.SolidColor = loaded.SolidColor
	} else if len(curState.Colors) > 0 {
		curState.SolidColor = curState.Colors[0]
	}
	if loaded.Bright > 0 && loaded.Bright <= 100 {
		curState.Bright = loaded.Bright
	}
	if loaded.Speed > 0 && loaded.Speed <= 100 {
		curState.Speed = loaded.Speed
	}
	if loaded.Coexist != nil {
		curState.Coexist = *loaded.Coexist
	}
	curState.SavedConfig = loaded.SavedConfig
	curState.Presets = loaded.Presets
	if loaded.SystemTheme.Volume != "" {
		curState.SystemTheme.Volume = loaded.SystemTheme.Volume
	}
	if loaded.SystemTheme.AlexaPrimary != "" {
		curState.SystemTheme.AlexaPrimary = loaded.SystemTheme.AlexaPrimary
	}
	if loaded.SystemTheme.AlexaSecond != "" {
		curState.SystemTheme.AlexaSecond = loaded.SystemTheme.AlexaSecond
	}
	if loaded.SystemTheme.BootPrimary != "" {
		curState.SystemTheme.BootPrimary = loaded.SystemTheme.BootPrimary
	}
	if loaded.SystemTheme.BootSecond != "" {
		curState.SystemTheme.BootSecond = loaded.SystemTheme.BootSecond
	}
}

func hex72ToAnimLine(durMs int, hex72 string) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d:", durMs)
	for i := 0; i < 12; i++ {
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteString(strings.ToUpper(hex72[i*6 : i*6+6]))
	}
	return sb.String()
}

func generateLayer0Anim(mode string, cols [][3]int, bright, speed int) string {
	dur := 55 - speed/3
	if dur < 22 {
		dur = 22
	}
	var lines []string
	lines = append(lines, "loop")

	switch mode {
	case "solid":
		lines = append(lines, hex72ToAnimLine(1000, buildExactFrame(cols[:1], bright)))
	case "exact", "per-led":
		lines = append(lines, hex72ToAnimLine(1000, buildExactFrame(cols, bright)))
	case "gradient":
		lines = append(lines, hex72ToAnimLine(1000, buildRingFrame(cols, 0, bright)))
	case "spin", "rainbow":
		c := cols
		if mode == "rainbow" {
			c, _ = parseColors([]string{"ff0000", "ffff00", "00ff00", "00ffff", "0000ff", "ff00ff"})
		}
		for f := 0; f < 72; f++ {
			lines = append(lines, hex72ToAnimLine(dur, buildRingFrame(c, float64(f)/72.0, bright)))
		}
	case "breathe":
		c := cols
		if len(c) == 1 {
			c = [][3]int{{0, 0, 0}, c[0]}
		}
		stepsPerCol := 32
		for idx := 0; idx < len(c); idx++ {
			next := (idx + 1) % len(c)
			for s := 0; s < stepsPerCol; s++ {
				w := math.Pow((1.0-math.Cos(float64(s)/float64(stepsPerCol)*math.Pi))/2.0, 1.4)
				rr := int(math.Round((float64(c[idx][0])*(1-w) + float64(c[next][0])*w) * float64(bright) / 100.0))
				gg := int(math.Round((float64(c[idx][1])*(1-w) + float64(c[next][1])*w) * float64(bright) / 100.0))
				bb := int(math.Round((float64(c[idx][2])*(1-w) + float64(c[next][2])*w) * float64(bright) / 100.0))
				cell := fmt.Sprintf("%02x%02x%02x", clampByte(rr), clampByte(gg), clampByte(bb))
				lines = append(lines, hex72ToAnimLine(dur, strings.Repeat(cell, 12)))
			}
		}
	case "comet":
		for f := 0; f < 72; f++ {
			head := float64(f) / 6.0
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				ahead := math.Mod(float64(i)-head+12.0, 12.0)
				intensity := 0.0
				if ahead < 1.0 {
					intensity = math.Pow(1.0-ahead, 1.5)
				} else if 12.0-ahead < 5.5 {
					intensity = math.Pow(1.0-(12.0-ahead)/5.5, 2.5)
				}
				c := cols[i%len(cols)]
				r := int(math.Round(float64(c[0]) * intensity * float64(bright) / 100.0))
				g := int(math.Round(float64(c[1]) * intensity * float64(bright) / 100.0))
				b := int(math.Round(float64(c[2]) * intensity * float64(bright) / 100.0))
				fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "aurora":
		c := [][3]int{{0, 255, 135}, {0, 229, 255}, {123, 44, 191}, {0, 180, 216}}
		if len(cols) >= 2 {
			c = cols
		}
		for f := 0; f < 72; f++ {
			t := 2.0 * math.Pi * float64(f) / 72.0
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				wave := (math.Sin(t+float64(i)*0.55) + 1.0) / 2.0
				shimmer := 0.55 + 0.45*math.Sin(t*2.0-float64(i)*0.8)
				scaled := wave * float64(len(c))
				idx := int(scaled) % len(c)
				next := (idx + 1) % len(c)
				fr := scaled - math.Floor(scaled)
				r := int(math.Round((float64(c[idx][0])*(1-fr) + float64(c[next][0])*fr) * shimmer * float64(bright) / 100.0))
				g := int(math.Round((float64(c[idx][1])*(1-fr) + float64(c[next][1])*fr) * shimmer * float64(bright) / 100.0))
				b := int(math.Round((float64(c[idx][2])*(1-fr) + float64(c[next][2])*fr) * shimmer * float64(bright) / 100.0))
				fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "sparkle":
		var lvl [12]float64
		var colIdx [12]int
		for f := 0; f < 72; f++ {
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				if rand.Float64() < 0.14 && lvl[i] < 0.30 {
					lvl[i] = 1.0
					colIdx[i] = rand.Intn(len(cols))
				} else {
					lvl[i] *= 0.86
				}
				c := cols[colIdx[i]%len(cols)]
				v := math.Pow(lvl[i], 1.5)
				r := int(math.Round(float64(c[0]) * v * float64(bright) / 100.0))
				g := int(math.Round(float64(c[1]) * v * float64(bright) / 100.0))
				b := int(math.Round(float64(c[2]) * v * float64(bright) / 100.0))
				fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "fire":
		var heat [12]float64
		for i := range heat {
			heat[i] = 0.6
		}
		for f := 0; f < 72; f++ {
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				target := 0.30 + rand.Float64()*0.70
				heat[i] = heat[i]*0.68 + target*0.32
				r := int(math.Round(255.0 * heat[i] * float64(bright) / 100.0))
				g := int(math.Round(95.0 * math.Pow(heat[i], 1.8) * float64(bright) / 100.0))
				b := int(math.Round(10.0 * math.Pow(heat[i], 3.0) * float64(bright) / 100.0))
				fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "pulse":
		for f := 0; f < 72; f++ {
			t := 2.0 * math.Pi * float64(f) / 72.0
			beat := math.Pow(math.Max(0, math.Sin(t)), 4) + 0.6*math.Pow(math.Max(0, math.Sin(t+0.7)), 6)
			if beat > 1.0 {
				beat = 1.0
			}
			beat = 0.06 + 0.94*math.Pow(beat, 1.3)
			lines = append(lines, hex72ToAnimLine(dur, buildExactFrame(cols, int(math.Round(float64(bright)*beat)))))
		}
	case "police":
		for half := 0; half < 2; half++ {
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				if (half == 0 && i < 6) || (half == 1 && i >= 6) {
					if half == 0 {
						fmt.Fprintf(&sb, "%02x0000", clampByte(255*bright/100))
					} else {
						fmt.Fprintf(&sb, "0000%02x", clampByte(255*bright/100))
					}
				} else {
					sb.WriteString("000000")
				}
			}
			lines = append(lines, hex72ToAnimLine(140, sb.String()))
		}
	case "kitt":
		for f := 0; f < 72; f++ {
			t := float64(f) / 36.0
			if t > 1.0 {
				t = 2.0 - t
			}
			head := t * 11.0
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				dist := math.Abs(head - float64(i))
				lvl := 0.0
				if dist < 3.2 {
					lvl = math.Pow(1.0-dist/3.2, 2.4)
				}
				c := cols[0]
				if len(cols) > 1 && dist > 0.8 {
					c = cols[1]
				}
				fmt.Fprintf(&sb, "%02x%02x%02x",
					clampByte(int(math.Round(float64(c[0])*lvl*float64(bright)/100.0))),
					clampByte(int(math.Round(float64(c[1])*lvl*float64(bright)/100.0))),
					clampByte(int(math.Round(float64(c[2])*lvl*float64(bright)/100.0))))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "plasma":
		for f := 0; f < 72; f++ {
			t := 2.0 * math.Pi * float64(f) / 72.0
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				a := float64(i) * math.Pi / 6.0
				v := (math.Sin(a+t) + math.Cos(2.0*a-t) + 2.0) / 4.0
				scaled := v * float64(len(cols))
				idx := int(scaled) % len(cols)
				next := (idx + 1) % len(cols)
				fr := scaled - math.Floor(scaled)
				r := int(math.Round((float64(cols[idx][0])*(1-fr) + float64(cols[next][0])*fr) * float64(bright) / 100.0))
				g := int(math.Round((float64(cols[idx][1])*(1-fr) + float64(cols[next][1])*fr) * float64(bright) / 100.0))
				b := int(math.Round((float64(cols[idx][2])*(1-fr) + float64(cols[next][2])*fr) * float64(bright) / 100.0))
				fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "meteor":
		for f := 0; f < 72; f++ {
			h1 := float64(f) / 6.0
			h2 := math.Mod(12.0-h1+6.0, 12.0)
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				a1 := math.Mod(float64(i)-h1+12.0, 12.0)
				a2 := math.Mod(h2-float64(i)+12.0, 12.0)
				l1, l2 := 0.0, 0.0
				if a1 < 1.0 {
					l1 = math.Pow(1.0-a1, 1.5)
				} else if 12.0-a1 < 4.5 {
					l1 = math.Pow(1.0-(12.0-a1)/4.5, 2.5)
				}
				if a2 < 1.0 {
					l2 = math.Pow(1.0-a2, 1.5)
				} else if 12.0-a2 < 4.5 {
					l2 = math.Pow(1.0-(12.0-a2)/4.5, 2.5)
				}
				c1 := cols[0]
				c2 := cols[len(cols)-1]
				r := clampByte(int(math.Round((float64(c1[0])*l1 + float64(c2[0])*l2) * float64(bright) / 100.0)))
				g := clampByte(int(math.Round((float64(c1[1])*l1 + float64(c2[1])*l2) * float64(bright) / 100.0)))
				b := clampByte(int(math.Round((float64(c1[2])*l1 + float64(c2[2])*l2) * float64(bright) / 100.0)))
				fmt.Fprintf(&sb, "%02x%02x%02x", r, g, b)
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "ripple":
		for f := 0; f < 72; f++ {
			prog := float64(f) / 71.0
			radius := prog*11.0 - 2.0
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				d := float64(i)
				if d > 6.0 {
					d = 12.0 - d
				}
				diff := math.Abs(d - radius)
				lvl := 0.0
				if diff < 3.0 {
					v := math.Cos(diff / 3.0 * math.Pi / 2.0)
					lvl = v * v
				}
				c := cols[i%len(cols)]
				fmt.Fprintf(&sb, "%02x%02x%02x",
					clampByte(int(math.Round(float64(c[0])*lvl*float64(bright)/100.0))),
					clampByte(int(math.Round(float64(c[1])*lvl*float64(bright)/100.0))),
					clampByte(int(math.Round(float64(c[2])*lvl*float64(bright)/100.0))))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "storm":
		var flash [12]float64
		for f := 0; f < 72; f++ {
			if rand.Float64() < 0.08 {
				center := rand.Intn(12)
				span := 1 + rand.Intn(3)
				for k := -span; k <= span; k++ {
					idx := (center + k + 12) % 12
					v := 1.0 - float64(absInt(k))/float64(span+1)
					if v > flash[idx] {
						flash[idx] = v
					}
				}
			}
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				fl := math.Pow(flash[i], 1.6)
				r := int(math.Round((10.0*(1-fl) + 225.0*fl) * float64(bright) / 100.0))
				g := int(math.Round((16.0*(1-fl) + 235.0*fl) * float64(bright) / 100.0))
				b := int(math.Round((55.0*(1-fl) + 255.0*fl) * float64(bright) / 100.0))
				fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
				flash[i] *= 0.72
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "candle":
		var glow [12]float64
		for i := range glow {
			glow[i] = 0.82
		}
		for f := 0; f < 72; f++ {
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				target := 0.65 + rand.Float64()*0.35
				glow[i] = glow[i]*0.82 + target*0.18
				r := int(math.Round(255.0 * glow[i] * float64(bright) / 100.0))
				g := int(math.Round(130.0 * math.Pow(glow[i], 1.3) * float64(bright) / 100.0))
				b := int(math.Round(18.0 * math.Pow(glow[i], 2.0) * float64(bright) / 100.0))
				fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "wipe":
		c := cols
		if len(c) < 2 {
			c = [][3]int{cols[0], {0, 0, 0}}
		}
		framesPerCol := 24
		for ci := 0; ci < len(c); ci++ {
			prev := c[(ci-1+len(c))%len(c)]
			cur := c[ci]
			for s := 0; s < framesPerCol; s++ {
				head := float64(s) / float64(framesPerCol) * 12.0
				var sb strings.Builder
				for i := 0; i < 12; i++ {
					t := head - float64(i)
					if t < 0 {
						t = 0
					} else if t > 1 {
						t = 1
					}
					t = t * t * (3 - 2*t)
					r := int(math.Round((float64(prev[0])*(1-t) + float64(cur[0])*t) * float64(bright) / 100.0))
					g := int(math.Round((float64(prev[1])*(1-t) + float64(cur[1])*t) * float64(bright) / 100.0))
					b := int(math.Round((float64(prev[2])*(1-t) + float64(cur[2])*t) * float64(bright) / 100.0))
					fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
				}
				lines = append(lines, hex72ToAnimLine(dur, sb.String()))
			}
		}
	case "mirror":
		for f := 0; f < 72; f++ {
			t := 2.0 * math.Pi * float64(f) / 72.0
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				d := float64(i)
				if d > 6.0 {
					d = 12.0 - d
				}
				v := (math.Sin(d*0.85-t) + 1.0) / 2.0
				scaled := v * float64(len(cols))
				idx := int(scaled) % len(cols)
				next := (idx + 1) % len(cols)
				fr := scaled - math.Floor(scaled)
				r := int(math.Round((float64(cols[idx][0])*(1-fr) + float64(cols[next][0])*fr) * float64(bright) / 100.0))
				g := int(math.Round((float64(cols[idx][1])*(1-fr) + float64(cols[next][1])*fr) * float64(bright) / 100.0))
				b := int(math.Round((float64(cols[idx][2])*(1-fr) + float64(cols[next][2])*fr) * float64(bright) / 100.0))
				fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "chase":
		for f := 0; f < 72; f++ {
			head := float64(f) / 72.0 * 12.0
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				v := (1.0 + math.Cos((float64(i)-head)*2.0*math.Pi/4.0)) / 2.0
				lvl := v * v
				c := cols[i%len(cols)]
				fmt.Fprintf(&sb, "%02x%02x%02x",
					clampByte(int(math.Round(float64(c[0])*lvl*float64(bright)/100.0))),
					clampByte(int(math.Round(float64(c[1])*lvl*float64(bright)/100.0))),
					clampByte(int(math.Round(float64(c[2])*lvl*float64(bright)/100.0))))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "matrix":
		for f := 0; f < 72; f++ {
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				// 3 staggered drops around the ring
				lvl := 0.0
				for k := 0; k < 3; k++ {
					h := math.Mod(float64(f)/6.0+float64(k)*4.0, 12.0)
					ahead := math.Mod(float64(i)-h+12.0, 12.0)
					v := 0.0
					if ahead < 0.9 {
						v = math.Pow(1.0-ahead/0.9, 1.5)
					} else if 12.0-ahead < 3.5 {
						v = math.Pow(1.0-(12.0-ahead)/3.5, 2.4)
					}
					if v > lvl {
						lvl = v
					}
				}
				r := int(math.Round(20.0 * math.Pow(lvl, 2.0) * float64(bright) / 100.0))
				g := int(math.Round(255.0 * lvl * float64(bright) / 100.0))
				b := int(math.Round(70.0 * math.Pow(lvl, 1.8) * float64(bright) / 100.0))
				fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "lava":
		for f := 0; f < 72; f++ {
			t := 2.0 * math.Pi * float64(f) / 72.0
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				a := float64(i) * math.Pi / 6.0
				blob1 := (math.Sin(a-t) + 1.0) / 2.0
				blob2 := (math.Sin(2.0*a+t) + 1.0) / 2.0
				lvl := 0.20 + 0.80*math.Pow(blob1*0.65+blob2*0.35, 1.8)
				scaled := (blob1*0.5 + blob2*0.5) * float64(len(cols))
				idx := int(scaled) % len(cols)
				next := (idx + 1) % len(cols)
				fr := scaled - math.Floor(scaled)
				r := int(math.Round((float64(cols[idx][0])*(1-fr) + float64(cols[next][0])*fr) * lvl * float64(bright) / 100.0))
				g := int(math.Round((float64(cols[idx][1])*(1-fr) + float64(cols[next][1])*fr) * lvl * float64(bright) / 100.0))
				b := int(math.Round((float64(cols[idx][2])*(1-fr) + float64(cols[next][2])*fr) * lvl * float64(bright) / 100.0))
				fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "bouncing":
		for f := 0; f < 72; f++ {
			u := float64(f) / 36.0
			if u > 1.0 {
				u = 2.0 - u
			}
			// Parabolic gravity bounce (fast at bottom LED 6, slow at top LED 0)
			pos := 6.0 * (1.0 - (1.0-u)*(1.0-u))
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				d := float64(i)
				if d > 6.0 {
					d = 12.0 - d
				}
				dist := math.Abs(d - pos)
				lvl := 0.0
				if dist < 2.2 {
					lvl = math.Pow(1.0-dist/2.2, 2.2)
				}
				c := cols[i%len(cols)]
				fmt.Fprintf(&sb, "%02x%02x%02x",
					clampByte(int(math.Round(float64(c[0])*lvl*float64(bright)/100.0))),
					clampByte(int(math.Round(float64(c[1])*lvl*float64(bright)/100.0))),
					clampByte(int(math.Round(float64(c[2])*lvl*float64(bright)/100.0))))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "twinkle":
		for f := 0; f < 72; f++ {
			t := 2.0 * math.Pi * float64(f) / 72.0
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				ph := float64(i)*1.73 + t*float64(1+(i%2))
				v := math.Pow((math.Sin(ph)+1.0)/2.0, 3.0)
				lvl := 0.08 + 0.92*v
				c := cols[i%len(cols)]
				fmt.Fprintf(&sb, "%02x%02x%02x",
					clampByte(int(math.Round(float64(c[0])*lvl*float64(bright)/100.0))),
					clampByte(int(math.Round(float64(c[1])*lvl*float64(bright)/100.0))),
					clampByte(int(math.Round(float64(c[2])*lvl*float64(bright)/100.0))))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "confetti":
		var lvl [12]float64
		var cIdx [12]int
		for f := 0; f < 72; f++ {
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				if rand.Float64() < 0.12 && lvl[i] < 0.25 {
					lvl[i] = 1.0
					cIdx[i] = rand.Intn(len(cols))
				} else {
					lvl[i] *= 0.88
				}
				v := math.Pow(lvl[i], 1.6)
				c := cols[cIdx[i]%len(cols)]
				fmt.Fprintf(&sb, "%02x%02x%02x",
					clampByte(int(math.Round(float64(c[0])*v*float64(bright)/100.0))),
					clampByte(int(math.Round(float64(c[1])*v*float64(bright)/100.0))),
					clampByte(int(math.Round(float64(c[2])*v*float64(bright)/100.0))))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "radar":
		for f := 0; f < 72; f++ {
			head := float64(f) / 6.0
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				ahead := math.Mod(float64(i)-head+12.0, 12.0)
				lvl := 0.04
				if ahead < 0.8 {
					lvl = math.Pow(1.0-ahead/0.8, 1.5)
				} else if 12.0-ahead < 6.5 {
					lvl = math.Max(0.04, math.Pow(1.0-(12.0-ahead)/6.5, 2.2))
				}
				c := cols[0]
				if i == 3 && ahead > 2.0 && ahead < 6.0 {
					// Subtle sonar blip echo
					c = cols[len(cols)-1]
					lvl = math.Max(lvl, 0.35*math.Sin((ahead-2.0)/4.0*math.Pi))
				}
				fmt.Fprintf(&sb, "%02x%02x%02x",
					clampByte(int(math.Round(float64(c[0])*lvl*float64(bright)/100.0))),
					clampByte(int(math.Round(float64(c[1])*lvl*float64(bright)/100.0))),
					clampByte(int(math.Round(float64(c[2])*lvl*float64(bright)/100.0))))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "dna":
		c1 := cols[0]
		c2 := cols[len(cols)-1]
		for f := 0; f < 72; f++ {
			t := 2.0 * math.Pi * float64(f) / 72.0
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				a := float64(i) * math.Pi / 6.0
				s1 := math.Pow((math.Sin(a*2.0-t)+1.0)/2.0, 2.0)
				s2 := math.Pow((math.Sin(a*2.0-t+math.Pi)+1.0)/2.0, 2.0)
				r := clampByte(int(math.Round((float64(c1[0])*s1 + float64(c2[0])*s2) * float64(bright) / 100.0)))
				g := clampByte(int(math.Round((float64(c1[1])*s1 + float64(c2[1])*s2) * float64(bright) / 100.0)))
				b := clampByte(int(math.Round((float64(c1[2])*s1 + float64(c2[2])*s2) * float64(bright) / 100.0)))
				fmt.Fprintf(&sb, "%02x%02x%02x", r, g, b)
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "waterfall":
		for f := 0; f < 72; f++ {
			p := float64(f) / 6.0
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				d := float64(i)
				if d > 6.0 {
					d = 12.0 - d
				}
				w1 := math.Pow((math.Sin(d*1.1-p)+1.0)/2.0, 2.0)
				w2 := math.Pow((math.Sin(d*2.1-p*1.5)+1.0)/2.0, 2.5)
				lvl := 0.15 + 0.85*(w1*0.65+w2*0.35)
				c := cols[i%len(cols)]
				r := clampByte(int(math.Round((float64(c[0])*lvl + 80.0*w2) * float64(bright) / 100.0)))
				g := clampByte(int(math.Round((float64(c[1])*lvl + 80.0*w2) * float64(bright) / 100.0)))
				b := clampByte(int(math.Round((float64(c[2])*lvl + 80.0*w2) * float64(bright) / 100.0)))
				fmt.Fprintf(&sb, "%02x%02x%02x", r, g, b)
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	case "prism":
		for f := 0; f < 72; f++ {
			t := 2.0 * math.Pi * float64(f) / 72.0
			var sb strings.Builder
			for i := 0; i < 12; i++ {
				a := float64(i) * math.Pi / 6.0
				r := math.Pow((math.Sin(a+t)+1.0)/2.0, 1.8) * 255.0 * float64(bright) / 100.0
				g := math.Pow((math.Sin(a+t*2.0+2.1)+1.0)/2.0, 1.8) * 255.0 * float64(bright) / 100.0
				b := math.Pow((math.Sin(a-t+4.2)+1.0)/2.0, 1.8) * 255.0 * float64(bright) / 100.0
				fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(int(math.Round(r))), clampByte(int(math.Round(g))), clampByte(int(math.Round(b))))
			}
			lines = append(lines, hex72ToAnimLine(dur, sb.String()))
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func applyCoexistLayer0Locked(animText string, bright int, skipWrite bool) error {
	if !skipWrite {
		if err := ensureOrigBackup(); err != nil {
			return err
		}
		if p, err := parseAnimationText(animText, false); err == nil {
			frameMu.Lock()
			coexistAnim = p
			frameMu.Unlock()
		}
		dst := filepath.Join(ledResDir, "zzz_rainbow.animation")
		if err := withRootRW(func() error {
			return installSystemFile(dst, []byte(animText))
		}); err != nil {
			return err
		}
		runCmd("stop", "ledcontroller")
	}
	if runCmd("getprop", "init.svc.ledcontroller") != "running" {
		runCmd("start", "ledcontroller")
		for i := 0; i < 15; i++ {
			if runCmd("getprop", "init.svc.ledcontroller") == "running" {
				break
			}
			time.Sleep(80 * time.Millisecond)
		}
		time.Sleep(150 * time.Millisecond)
	}
	runCmd("ledctrl", "-a", "off")
	runCmd("ledctrl", "-b", strconv.Itoa(bright))
	runCmd("ledctrl", "-s", "zzz_rainbow")
	return nil
}

func initUinput() {
	f, err := os.OpenFile("/dev/uinput", os.O_WRONLY, 0)
	if err != nil {
		return
	}
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), 0x40045564, 1); e != 0 { // UI_SET_EVBIT EV_KEY
		f.Close()
		return
	}
	for _, code := range []uintptr{113, 114, 138} {
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), 0x40045565, code) // UI_SET_KEYBIT
	}
	buf := make([]byte, 1116)
	copy(buf[0:80], "mtk-kpd")
	binary.LittleEndian.PutUint16(buf[80:82], 0x0019) // BUS_HOST
	binary.LittleEndian.PutUint16(buf[82:84], 0x2454) // vendor
	binary.LittleEndian.PutUint16(buf[84:86], 0x6500) // product
	binary.LittleEndian.PutUint16(buf[86:88], 0x0010) // version
	if _, err := f.Write(buf); err != nil {
		f.Close()
		return
	}
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, f.Fd(), 0x5501, 0); e != 0 { // UI_DEV_CREATE
		f.Close()
		return
	}
	uinputMu.Lock()
	uinputFile = f
	uinputMu.Unlock()
}

func emitUinputEvent(typ, code uint16, val int32) {
	uinputMu.Lock()
	f := uinputFile
	if f != nil {
		var ev [16]byte
		binary.LittleEndian.PutUint16(ev[8:10], typ)
		binary.LittleEndian.PutUint16(ev[10:12], code)
		binary.LittleEndian.PutUint32(ev[12:16], uint32(val))
		_, _ = f.Write(ev[:])
	}
	uinputMu.Unlock()
}

func emitUinputKeyTap(code uint16) {
	emitUinputEvent(1, code, 1)
	emitUinputEvent(0, 0, 0)
	time.Sleep(25 * time.Millisecond)
	emitUinputEvent(1, code, 0)
	emitUinputEvent(0, 0, 0)
}

func setInputGrab(grab bool) {
	var arg uintptr
	if grab {
		arg = 1
	}
	if fd := ev2Fd.Load(); fd != 0 {
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, fd, 0x40044590, arg)
	}
}

func applyLEDLocked(req ledReq, persist bool) error {
	if req.Bright <= 0 || req.Bright > 100 {
		req.Bright = 80
	}
	if req.Speed <= 0 || req.Speed > 100 {
		req.Speed = 35
	}
	if req.Coexist != nil {
		curState.Coexist = *req.Coexist
	}

	stopAnimLocked()

	normColors := make([]string, 0, len(req.Colors))
	for _, c := range req.Colors {
		if nc, err := normalizeHex(c); err == nil {
			normColors = append(normColors, nc)
		}
	}

	if req.Mode != "music" {
		setInputGrab(false)
	}

	if curState.Coexist && req.Mode != "restore" && req.Mode != "alexa" && req.Mode != "off" && req.Mode != "monitor" && req.Mode != "music" && req.Mode != "visualizer" {
		list := req.Colors
		if req.Mode == "rainbow" {
			list = []string{"ff0000", "ffff00", "00ff00", "00ffff", "0000ff", "ff00ff"}
		}
		cols, err := parseColors(list)
		if err != nil {
			return err
		}
		if req.Mode == "exact" || req.Mode == "per-led" {
			curState.Mode = "per-led"
		} else {
			curState.Mode = req.Mode
		}
		if req.Mode == "solid" && len(normColors) > 0 {
			curState.SolidColor = normColors[0]
		}
		if len(normColors) > 0 {
			curState.Colors = normColors
		}
		curState.Bright = req.Bright
		curState.Speed = req.Speed
		animText := ""
		if !req.SkipWrite {
			animText = generateLayer0Anim(req.Mode, cols, 100, req.Speed)
		}
		if err := applyCoexistLayer0Locked(animText, req.Bright, req.SkipWrite); err != nil {
			return err
		}
		if persist {
			_ = saveStateLocked()
		}
		return nil
	}

	switch req.Mode {
	case "kitt", "plasma", "meteor", "ripple", "storm", "candle", "wipe", "mirror", "chase", "matrix", "lava", "bouncing", "twinkle", "confetti", "radar", "dna", "waterfall", "prism":
		cols, err := parseColors(req.Colors)
		if err != nil {
			return err
		}
		curState.Mode = req.Mode
		if len(normColors) > 0 {
			curState.Colors = normColors
		}
		runCmd("stop", "ledcontroller")
		ch := make(chan struct{})
		stopCh = ch
		mode := req.Mode
		bright := req.Bright
		step := 0.008 + float64(req.Speed)*0.0007
		go func() {
			ticker := time.NewTicker(33 * time.Millisecond)
			defer ticker.Stop()
			phase := 0.0
			var flash [12]float64
			var glow [12]float64
			var confLvl [12]float64
			var confIdx [12]int
			for i := range glow {
				glow[i] = 0.82
			}
			wipeIdx := 0
			wipeCols := cols
			if len(wipeCols) < 2 {
				wipeCols = [][3]int{cols[0], {0, 0, 0}}
			}
			for {
				select {
				case <-ch:
					return
				case <-ticker.C:
					var sb strings.Builder
					switch mode {
					case "storm":
						if rand.Float64() < 0.06 {
							center := rand.Intn(12)
							span := 1 + rand.Intn(3)
							for k := -span; k <= span; k++ {
								idx := (center + k + 12) % 12
								v := 1.0 - float64(absInt(k))/float64(span+1)
								if v > flash[idx] {
									flash[idx] = v
								}
							}
						}
						for i := 0; i < 12; i++ {
							fl := math.Pow(flash[i], 1.6)
							r := int(math.Round((10.0*(1-fl) + 225.0*fl) * float64(bright) / 100.0))
							g := int(math.Round((16.0*(1-fl) + 235.0*fl) * float64(bright) / 100.0))
							b := int(math.Round((55.0*(1-fl) + 255.0*fl) * float64(bright) / 100.0))
							fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
							flash[i] *= 0.72
						}
					case "candle":
						for i := 0; i < 12; i++ {
							target := 0.65 + rand.Float64()*0.35
							glow[i] = glow[i]*0.82 + target*0.18
							r := int(math.Round(255.0 * glow[i] * float64(bright) / 100.0))
							g := int(math.Round(130.0 * math.Pow(glow[i], 1.3) * float64(bright) / 100.0))
							b := int(math.Round(18.0 * math.Pow(glow[i], 2.0) * float64(bright) / 100.0))
							fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
						}
					case "wipe":
						prev := wipeCols[(wipeIdx-1+len(wipeCols))%len(wipeCols)]
						cur := wipeCols[wipeIdx%len(wipeCols)]
						head := phase * 12.0
						for i := 0; i < 12; i++ {
							t := head - float64(i)
							if t < 0 {
								t = 0
							} else if t > 1 {
								t = 1
							}
							t = t * t * (3 - 2*t)
							r := int(math.Round((float64(prev[0])*(1-t) + float64(cur[0])*t) * float64(bright) / 100.0))
							g := int(math.Round((float64(prev[1])*(1-t) + float64(cur[1])*t) * float64(bright) / 100.0))
							b := int(math.Round((float64(prev[2])*(1-t) + float64(cur[2])*t) * float64(bright) / 100.0))
							fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
						}
						if phase+step >= 1.0 {
							wipeIdx = (wipeIdx + 1) % len(wipeCols)
						}
					case "mirror":
						t := phase * 2.0 * math.Pi
						for i := 0; i < 12; i++ {
							d := float64(i)
							if d > 6.0 {
								d = 12.0 - d
							}
							v := (math.Sin(d*0.85-t) + 1.0) / 2.0
							scaled := v * float64(len(cols))
							idx := int(scaled) % len(cols)
							next := (idx + 1) % len(cols)
							fr := scaled - math.Floor(scaled)
							r := int(math.Round((float64(cols[idx][0])*(1-fr) + float64(cols[next][0])*fr) * float64(bright) / 100.0))
							g := int(math.Round((float64(cols[idx][1])*(1-fr) + float64(cols[next][1])*fr) * float64(bright) / 100.0))
							b := int(math.Round((float64(cols[idx][2])*(1-fr) + float64(cols[next][2])*fr) * float64(bright) / 100.0))
							fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
						}
					case "chase":
						head := phase * 12.0
						for i := 0; i < 12; i++ {
							v := (1.0 + math.Cos((float64(i)-head)*2.0*math.Pi/4.0)) / 2.0
							lvl := v * v
							c := cols[i%len(cols)]
							fmt.Fprintf(&sb, "%02x%02x%02x",
								clampByte(int(math.Round(float64(c[0])*lvl*float64(bright)/100.0))),
								clampByte(int(math.Round(float64(c[1])*lvl*float64(bright)/100.0))),
								clampByte(int(math.Round(float64(c[2])*lvl*float64(bright)/100.0))))
						}
					case "matrix":
						for i := 0; i < 12; i++ {
							lvl := 0.0
							for k := 0; k < 3; k++ {
								h := math.Mod(phase*12.0+float64(k)*4.0, 12.0)
								ahead := math.Mod(float64(i)-h+12.0, 12.0)
								v := 0.0
								if ahead < 0.9 {
									v = math.Pow(1.0-ahead/0.9, 1.5)
								} else if 12.0-ahead < 3.5 {
									v = math.Pow(1.0-(12.0-ahead)/3.5, 2.4)
								}
								if v > lvl {
									lvl = v
								}
							}
							r := int(math.Round(20.0 * math.Pow(lvl, 2.0) * float64(bright) / 100.0))
							g := int(math.Round(255.0 * lvl * float64(bright) / 100.0))
							b := int(math.Round(70.0 * math.Pow(lvl, 1.8) * float64(bright) / 100.0))
							fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
						}
					case "lava":
						t := phase * 2.0 * math.Pi
						for i := 0; i < 12; i++ {
							a := float64(i) * math.Pi / 6.0
							blob1 := (math.Sin(a-t) + 1.0) / 2.0
							blob2 := (math.Sin(2.0*a+t) + 1.0) / 2.0
							lvl := 0.20 + 0.80*math.Pow(blob1*0.65+blob2*0.35, 1.8)
							scaled := (blob1*0.5 + blob2*0.5) * float64(len(cols))
							idx := int(scaled) % len(cols)
							next := (idx + 1) % len(cols)
							fr := scaled - math.Floor(scaled)
							r := int(math.Round((float64(cols[idx][0])*(1-fr) + float64(cols[next][0])*fr) * lvl * float64(bright) / 100.0))
							g := int(math.Round((float64(cols[idx][1])*(1-fr) + float64(cols[next][1])*fr) * lvl * float64(bright) / 100.0))
							b := int(math.Round((float64(cols[idx][2])*(1-fr) + float64(cols[next][2])*fr) * lvl * float64(bright) / 100.0))
							fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
						}
					case "bouncing":
						u := phase * 2.0
						if u > 1.0 {
							u = 2.0 - u
						}
						pos := 6.0 * (1.0 - (1.0-u)*(1.0-u))
						for i := 0; i < 12; i++ {
							d := float64(i)
							if d > 6.0 {
								d = 12.0 - d
							}
							dist := math.Abs(d - pos)
							lvl := 0.0
							if dist < 2.2 {
								lvl = math.Pow(1.0-dist/2.2, 2.2)
							}
							c := cols[i%len(cols)]
							fmt.Fprintf(&sb, "%02x%02x%02x",
								clampByte(int(math.Round(float64(c[0])*lvl*float64(bright)/100.0))),
								clampByte(int(math.Round(float64(c[1])*lvl*float64(bright)/100.0))),
								clampByte(int(math.Round(float64(c[2])*lvl*float64(bright)/100.0))))
						}
					case "twinkle":
						t := phase * 2.0 * math.Pi
						for i := 0; i < 12; i++ {
							ph := float64(i)*1.73 + t*float64(1+(i%2))
							v := math.Pow((math.Sin(ph)+1.0)/2.0, 3.0)
							lvl := 0.08 + 0.92*v
							c := cols[i%len(cols)]
							fmt.Fprintf(&sb, "%02x%02x%02x",
								clampByte(int(math.Round(float64(c[0])*lvl*float64(bright)/100.0))),
								clampByte(int(math.Round(float64(c[1])*lvl*float64(bright)/100.0))),
								clampByte(int(math.Round(float64(c[2])*lvl*float64(bright)/100.0))))
						}
					case "confetti":
						for i := 0; i < 12; i++ {
							if rand.Float64() < 0.12 && confLvl[i] < 0.25 {
								confLvl[i] = 1.0
								confIdx[i] = rand.Intn(len(cols))
							} else {
								confLvl[i] *= 0.88
							}
							v := math.Pow(confLvl[i], 1.6)
							c := cols[confIdx[i]%len(cols)]
							fmt.Fprintf(&sb, "%02x%02x%02x",
								clampByte(int(math.Round(float64(c[0])*v*float64(bright)/100.0))),
								clampByte(int(math.Round(float64(c[1])*v*float64(bright)/100.0))),
								clampByte(int(math.Round(float64(c[2])*v*float64(bright)/100.0))))
						}
					case "radar":
						head := phase * 12.0
						for i := 0; i < 12; i++ {
							ahead := math.Mod(float64(i)-head+12.0, 12.0)
							lvl := 0.04
							if ahead < 0.8 {
								lvl = math.Pow(1.0-ahead/0.8, 1.5)
							} else if 12.0-ahead < 6.5 {
								lvl = math.Max(0.04, math.Pow(1.0-(12.0-ahead)/6.5, 2.2))
							}
							c := cols[0]
							if i == 3 && ahead > 2.0 && ahead < 6.0 {
								c = cols[len(cols)-1]
								lvl = math.Max(lvl, 0.35*math.Sin((ahead-2.0)/4.0*math.Pi))
							}
							fmt.Fprintf(&sb, "%02x%02x%02x",
								clampByte(int(math.Round(float64(c[0])*lvl*float64(bright)/100.0))),
								clampByte(int(math.Round(float64(c[1])*lvl*float64(bright)/100.0))),
								clampByte(int(math.Round(float64(c[2])*lvl*float64(bright)/100.0))))
						}
					case "dna":
						c1 := cols[0]
						c2 := cols[len(cols)-1]
						t := phase * 2.0 * math.Pi
						for i := 0; i < 12; i++ {
							a := float64(i) * math.Pi / 6.0
							s1 := math.Pow((math.Sin(a*2.0-t)+1.0)/2.0, 2.0)
							s2 := math.Pow((math.Sin(a*2.0-t+math.Pi)+1.0)/2.0, 2.0)
							r := clampByte(int(math.Round((float64(c1[0])*s1 + float64(c2[0])*s2) * float64(bright) / 100.0)))
							g := clampByte(int(math.Round((float64(c1[1])*s1 + float64(c2[1])*s2) * float64(bright) / 100.0)))
							b := clampByte(int(math.Round((float64(c1[2])*s1 + float64(c2[2])*s2) * float64(bright) / 100.0)))
							fmt.Fprintf(&sb, "%02x%02x%02x", r, g, b)
						}
					case "waterfall":
						p := phase * 12.0
						for i := 0; i < 12; i++ {
							d := float64(i)
							if d > 6.0 {
								d = 12.0 - d
							}
							w1 := math.Pow((math.Sin(d*1.1-p)+1.0)/2.0, 2.0)
							w2 := math.Pow((math.Sin(d*2.1-p*1.5)+1.0)/2.0, 2.5)
							lvl := 0.15 + 0.85*(w1*0.65+w2*0.35)
							c := cols[i%len(cols)]
							r := clampByte(int(math.Round((float64(c[0])*lvl + 80.0*w2) * float64(bright) / 100.0)))
							g := clampByte(int(math.Round((float64(c[1])*lvl + 80.0*w2) * float64(bright) / 100.0)))
							b := clampByte(int(math.Round((float64(c[2])*lvl + 80.0*w2) * float64(bright) / 100.0)))
							fmt.Fprintf(&sb, "%02x%02x%02x", r, g, b)
						}
					case "prism":
						t := phase * 2.0 * math.Pi
						for i := 0; i < 12; i++ {
							a := float64(i) * math.Pi / 6.0
							r := math.Pow((math.Sin(a+t)+1.0)/2.0, 1.8) * 255.0 * float64(bright) / 100.0
							g := math.Pow((math.Sin(a+t*2.0+2.1)+1.0)/2.0, 1.8) * 255.0 * float64(bright) / 100.0
							b := math.Pow((math.Sin(a-t+4.2)+1.0)/2.0, 1.8) * 255.0 * float64(bright) / 100.0
							fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(int(math.Round(r))), clampByte(int(math.Round(g))), clampByte(int(math.Round(b))))
						}
					case "kitt":
						t := phase * 2.0
						if t > 1.0 {
							t = 2.0 - t
						}
						head := t * 11.0
						for i := 0; i < 12; i++ {
							dist := math.Abs(head - float64(i))
							lvl := 0.0
							if dist < 3.0 {
								lvl = math.Pow(1.0-dist/3.0, 2.2)
							}
							c := cols[0]
							if len(cols) > 1 && dist > 0.8 {
								c = cols[1]
							}
							fmt.Fprintf(&sb, "%02x%02x%02x",
								clampByte(int(math.Round(float64(c[0])*lvl*float64(bright)/100.0))),
								clampByte(int(math.Round(float64(c[1])*lvl*float64(bright)/100.0))),
								clampByte(int(math.Round(float64(c[2])*lvl*float64(bright)/100.0))))
						}
					case "plasma":
						t := phase * 2.0 * math.Pi
						for i := 0; i < 12; i++ {
							a := float64(i) * math.Pi / 6.0
							v := (math.Sin(a+t) + math.Cos(2.0*a-t) + 2.0) / 4.0
							scaled := v * float64(len(cols))
							idx := int(scaled) % len(cols)
							next := (idx + 1) % len(cols)
							fr := scaled - math.Floor(scaled)
							r := int(math.Round((float64(cols[idx][0])*(1-fr) + float64(cols[next][0])*fr) * float64(bright) / 100.0))
							g := int(math.Round((float64(cols[idx][1])*(1-fr) + float64(cols[next][1])*fr) * float64(bright) / 100.0))
							b := int(math.Round((float64(cols[idx][2])*(1-fr) + float64(cols[next][2])*fr) * float64(bright) / 100.0))
							fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
						}
					case "meteor":
						h1 := phase * 12.0
						h2 := math.Mod(12.0-h1+6.0, 12.0)
						for i := 0; i < 12; i++ {
							a1 := math.Mod(float64(i)-h1+12.0, 12.0)
							a2 := math.Mod(h2-float64(i)+12.0, 12.0)
							l1, l2 := 0.0, 0.0
							if a1 < 1.0 {
								l1 = math.Pow(1.0-a1, 1.5)
							} else if 12.0-a1 < 4.5 {
								l1 = math.Pow(1.0-(12.0-a1)/4.5, 2.5)
							}
							if a2 < 1.0 {
								l2 = math.Pow(1.0-a2, 1.5)
							} else if 12.0-a2 < 4.5 {
								l2 = math.Pow(1.0-(12.0-a2)/4.5, 2.5)
							}
							c1 := cols[0]
							c2 := cols[len(cols)-1]
							r := clampByte(int(math.Round((float64(c1[0])*l1 + float64(c2[0])*l2) * float64(bright) / 100.0)))
							g := clampByte(int(math.Round((float64(c1[1])*l1 + float64(c2[1])*l2) * float64(bright) / 100.0)))
							b := clampByte(int(math.Round((float64(c1[2])*l1 + float64(c2[2])*l2) * float64(bright) / 100.0)))
							fmt.Fprintf(&sb, "%02x%02x%02x", r, g, b)
						}
					case "ripple":
						radius := phase*11.0 - 2.0
						for i := 0; i < 12; i++ {
							d := float64(i)
							if d > 6.0 {
								d = 12.0 - d
							}
							diff := math.Abs(d - radius)
							lvl := 0.0
							if diff < 3.0 {
								v := math.Cos(diff / 3.0 * math.Pi / 2.0)
								lvl = v * v
							}
							c := cols[i%len(cols)]
							fmt.Fprintf(&sb, "%02x%02x%02x",
								clampByte(int(math.Round(float64(c[0])*lvl*float64(bright)/100.0))),
								clampByte(int(math.Round(float64(c[1])*lvl*float64(bright)/100.0))),
								clampByte(int(math.Round(float64(c[2])*lvl*float64(bright)/100.0))))
						}
					}
					_ = writeFrame(sb.String())
					phase = math.Mod(phase+step, 1.0)
				}
			}
		}()
	case "visualizer":
		cols, err := parseColors(req.Colors)
		if err != nil {
			cols = [][3]int{{0, 229, 255}, {255, 0, 170}}
		}
		curState.Mode = "visualizer"
		if len(normColors) > 0 {
			curState.Colors = normColors
		}
		runCmd("stop", "ledcontroller")
		ch := make(chan struct{})
		stopCh = ch
		bright := req.Bright
		go func() {
			ticker := time.NewTicker(33 * time.Millisecond)
			defer ticker.Stop()
			tick := 0
			for {
				_ = writeFrame(buildVisualizerFrame(cols, bright, tick))
				tick++
				select {
				case <-ch:
					return
				case <-ticker.C:
				}
			}
		}()
	case "music":
		curState.Mode = "music"
		setInputGrab(true)
		runCmd("stop", "ledcontroller")
		ch := make(chan struct{})
		stopCh = ch
		bright := req.Bright
		go func() {
			ticker := time.NewTicker(150 * time.Millisecond)
			defer ticker.Stop()
			tick := 0
			for {
				_ = writeFrame(buildMusicFrame(bright, tick))
				tick++
				select {
				case <-ch:
					return
				case <-ticker.C:
				}
			}
		}()
	case "monitor":
		curState.Mode = "monitor"
		runCmd("stop", "ledcontroller")
		ch := make(chan struct{})
		stopCh = ch
		bright := req.Bright
		go func() {
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			tick := 0
			for {
				_ = writeFrame(buildMonitorFrame(bright, tick))
				tick++
				select {
				case <-ch:
					return
				case <-ticker.C:
				}
			}
		}()
	case "restore", "alexa":
		curState.Mode = "alexa"
		runCmd("start", "ledcontroller")
		runCmd("ledctrl", "-u", "zzz_rainbow")
	case "off":
		curState.Mode = "off"
		runCmd("stop", "ledcontroller")
		_ = writeFrame(strings.Repeat("000000", 12))
	case "solid":
		cols, err := parseColors(req.Colors)
		if err != nil {
			return err
		}
		curState.Mode = "solid"
		if len(normColors) > 0 {
			curState.SolidColor = normColors[0]
			curState.Colors = normColors
		}
		runCmd("stop", "ledcontroller")
		_ = writeFrame(buildExactFrame(cols[:1], req.Bright))
	case "exact", "per-led":
		cols, err := parseColors(req.Colors)
		if err != nil {
			return err
		}
		curState.Mode = "per-led"
		if len(normColors) > 0 {
			curState.Colors = normColors
		}
		runCmd("stop", "ledcontroller")
		_ = writeFrame(buildExactFrame(cols, req.Bright))
	case "gradient":
		cols, err := parseColors(req.Colors)
		if err != nil {
			return err
		}
		curState.Mode = "gradient"
		if len(normColors) > 0 {
			curState.Colors = normColors
		}
		runCmd("stop", "ledcontroller")
		_ = writeFrame(buildRingFrame(cols, 0, req.Bright))
	case "spin", "rainbow":
		list := req.Colors
		if req.Mode == "rainbow" {
			list = []string{"ff0000", "ffff00", "00ff00", "00ffff", "0000ff", "ff00ff"}
		}
		cols, err := parseColors(list)
		if err != nil {
			return err
		}
		curState.Mode = req.Mode
		if len(normColors) > 0 {
			curState.Colors = normColors
		}
		runCmd("stop", "ledcontroller")
		ch := make(chan struct{})
		stopCh = ch
		step := 0.004 + float64(req.Speed)*0.0005
		bright := req.Bright
		go func() {
			ticker := time.NewTicker(33 * time.Millisecond)
			defer ticker.Stop()
			phase := 0.0
			for {
				select {
				case <-ch:
					return
				case <-ticker.C:
					_ = writeFrame(buildRingFrame(cols, phase, bright))
					phase = math.Mod(phase+step, 1.0)
				}
			}
		}()
	case "breathe":
		cols, err := parseColors(req.Colors)
		if err != nil {
			return err
		}
		if len(cols) == 1 {
			cols = [][3]int{{0, 0, 0}, cols[0]}
		}
		curState.Mode = "breathe"
		if len(normColors) > 0 {
			curState.Colors = normColors
		}
		runCmd("stop", "ledcontroller")
		ch := make(chan struct{})
		stopCh = ch
		step := 0.005 + float64(req.Speed)*0.0005
		bright := req.Bright
		go func() {
			ticker := time.NewTicker(33 * time.Millisecond)
			defer ticker.Stop()
			pos := 0.0
			n := len(cols)
			for {
				select {
				case <-ch:
					return
				case <-ticker.C:
					idx := int(pos) % n
					next := (idx + 1) % n
					frac := pos - math.Floor(pos)
					w := (1.0 - math.Cos(frac*math.Pi)) / 2.0
					rr := int(math.Round((float64(cols[idx][0])*(1-w) + float64(cols[next][0])*w) * float64(bright) / 100.0))
					gg := int(math.Round((float64(cols[idx][1])*(1-w) + float64(cols[next][1])*w) * float64(bright) / 100.0))
					bb := int(math.Round((float64(cols[idx][2])*(1-w) + float64(cols[next][2])*w) * float64(bright) / 100.0))
					cell := fmt.Sprintf("%02x%02x%02x", clampByte(rr), clampByte(gg), clampByte(bb))
					_ = writeFrame(strings.Repeat(cell, 12))
					pos = math.Mod(pos+step, float64(n))
				}
			}
		}()
	case "comet":
		cols, err := parseColors(req.Colors)
		if err != nil {
			return err
		}
		curState.Mode = "comet"
		if len(normColors) > 0 {
			curState.Colors = normColors
		}
		runCmd("stop", "ledcontroller")
		ch := make(chan struct{})
		stopCh = ch
		step := 0.06 + float64(req.Speed)*0.004
		bright := req.Bright
		go func() {
			ticker := time.NewTicker(33 * time.Millisecond)
			defer ticker.Stop()
			head := 0.0
			for {
				select {
				case <-ch:
					return
				case <-ticker.C:
					var sb strings.Builder
					for i := 0; i < 12; i++ {
						ahead := math.Mod(float64(i)-head+12.0, 12.0)
						intensity := 0.0
						if ahead < 1.0 {
							intensity = math.Pow(1.0-ahead, 1.5)
						} else if 12.0-ahead < 5.5 {
							intensity = math.Pow(1.0-(12.0-ahead)/5.5, 2.5)
						}
						c := cols[i%len(cols)]
						r := int(math.Round(float64(c[0]) * intensity * float64(bright) / 100.0))
						g := int(math.Round(float64(c[1]) * intensity * float64(bright) / 100.0))
						b := int(math.Round(float64(c[2]) * intensity * float64(bright) / 100.0))
						fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
					}
					_ = writeFrame(sb.String())
					head = math.Mod(head+step, 12.0)
				}
			}
		}()
	case "sparkle":
		cols, err := parseColors(req.Colors)
		if err != nil {
			return err
		}
		curState.Mode = "sparkle"
		if len(normColors) > 0 {
			curState.Colors = normColors
		}
		runCmd("stop", "ledcontroller")
		ch := make(chan struct{})
		stopCh = ch
		bright := req.Bright
		spd := req.Speed
		go func() {
			ticker := time.NewTicker(40 * time.Millisecond)
			defer ticker.Stop()
			var lvl [12]float64
			var colIdx [12]int
			decay := 0.84 - float64(spd)*0.0015
			if decay < 0.65 {
				decay = 0.65
			}
			chance := 0.12 + float64(spd)*0.003
			for {
				select {
				case <-ch:
					return
				case <-ticker.C:
					var sb strings.Builder
					for i := 0; i < 12; i++ {
						if rand.Float64() < chance && lvl[i] < 0.35 {
							lvl[i] = 1.0
							colIdx[i] = rand.Intn(len(cols))
						} else {
							lvl[i] *= decay
						}
						c := cols[colIdx[i]%len(cols)]
						r := int(math.Round(float64(c[0]) * lvl[i] * float64(bright) / 100.0))
						g := int(math.Round(float64(c[1]) * lvl[i] * float64(bright) / 100.0))
						b := int(math.Round(float64(c[2]) * lvl[i] * float64(bright) / 100.0))
						fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
					}
					_ = writeFrame(sb.String())
				}
			}
		}()
	case "fire":
		curState.Mode = "fire"
		if len(normColors) > 0 {
			curState.Colors = normColors
		}
		runCmd("stop", "ledcontroller")
		ch := make(chan struct{})
		stopCh = ch
		bright := req.Bright
		go func() {
			ticker := time.NewTicker(33 * time.Millisecond)
			defer ticker.Stop()
			var heat [12]float64
			for i := range heat {
				heat[i] = 0.6
			}
			for {
				select {
				case <-ch:
					return
				case <-ticker.C:
					var sb strings.Builder
					for i := 0; i < 12; i++ {
						target := 0.30 + rand.Float64()*0.70
						heat[i] = heat[i]*0.68 + target*0.32
						r := int(math.Round(255.0 * heat[i] * float64(bright) / 100.0))
						g := int(math.Round(95.0 * math.Pow(heat[i], 1.8) * float64(bright) / 100.0))
						b := int(math.Round(10.0 * math.Pow(heat[i], 3.0) * float64(bright) / 100.0))
						fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
					}
					_ = writeFrame(sb.String())
				}
			}
		}()
	case "aurora":
		cols := [][3]int{{0, 255, 135}, {0, 229, 255}, {123, 44, 191}, {0, 180, 216}}
		if len(req.Colors) >= 2 {
			if parsed, err := parseColors(req.Colors); err == nil {
				cols = parsed
			}
		}
		curState.Mode = "aurora"
		if len(normColors) > 0 {
			curState.Colors = normColors
		}
		runCmd("stop", "ledcontroller")
		ch := make(chan struct{})
		stopCh = ch
		step := 0.015 + float64(req.Speed)*0.0012
		bright := req.Bright
		go func() {
			ticker := time.NewTicker(33 * time.Millisecond)
			defer ticker.Stop()
			t := 0.0
			for {
				select {
				case <-ch:
					return
				case <-ticker.C:
					var sb strings.Builder
					for i := 0; i < 12; i++ {
						wave := (math.Sin(t+float64(i)*0.55) + 1.0) / 2.0
						shimmer := 0.55 + 0.45*math.Sin(t*1.7-float64(i)*0.8)
						scaled := wave * float64(len(cols))
						idx := int(scaled) % len(cols)
						next := (idx + 1) % len(cols)
						f := scaled - math.Floor(scaled)
						r := int(math.Round((float64(cols[idx][0])*(1-f) + float64(cols[next][0])*f) * shimmer * float64(bright) / 100.0))
						g := int(math.Round((float64(cols[idx][1])*(1-f) + float64(cols[next][1])*f) * shimmer * float64(bright) / 100.0))
						b := int(math.Round((float64(cols[idx][2])*(1-f) + float64(cols[next][2])*f) * shimmer * float64(bright) / 100.0))
						fmt.Fprintf(&sb, "%02x%02x%02x", clampByte(r), clampByte(g), clampByte(b))
					}
					_ = writeFrame(sb.String())
					t += step
				}
			}
		}()
	case "pulse":
		cols, err := parseColors(req.Colors)
		if err != nil {
			return err
		}
		curState.Mode = "pulse"
		if len(normColors) > 0 {
			curState.Colors = normColors
		}
		runCmd("stop", "ledcontroller")
		ch := make(chan struct{})
		stopCh = ch
		step := 0.03 + float64(req.Speed)*0.002
		bright := req.Bright
		go func() {
			ticker := time.NewTicker(33 * time.Millisecond)
			defer ticker.Stop()
			t := 0.0
			for {
				select {
				case <-ch:
					return
				case <-ticker.C:
					beat := math.Pow(math.Max(0, math.Sin(t)), 4) + 0.6*math.Pow(math.Max(0, math.Sin(t+0.7)), 6)
					if beat > 1.0 {
						beat = 1.0
					}
					beat = 0.08 + 0.92*beat
					_ = writeFrame(buildExactFrame(cols, int(math.Round(float64(bright)*beat))))
					t += step
				}
			}
		}()
	case "police":
		curState.Mode = "police"
		if len(normColors) > 0 {
			curState.Colors = normColors
		}
		runCmd("stop", "ledcontroller")
		ch := make(chan struct{})
		stopCh = ch
		bright := req.Bright
		step := 0.08 + float64(req.Speed)*0.004
		go func() {
			ticker := time.NewTicker(33 * time.Millisecond)
			defer ticker.Stop()
			phase := 0.0
			for {
				select {
				case <-ch:
					return
				case <-ticker.C:
					var sb strings.Builder
					half := int(phase) % 2
					for i := 0; i < 12; i++ {
						if (half == 0 && i < 6) || (half == 1 && i >= 6) {
							if half == 0 {
								fmt.Fprintf(&sb, "%02x0000", clampByte(255*bright/100))
							} else {
								fmt.Fprintf(&sb, "0000%02x", clampByte(255*bright/100))
							}
						} else {
							sb.WriteString("000000")
						}
					}
					_ = writeFrame(sb.String())
					phase += step
				}
			}
		}()
	default:
		return fmt.Errorf("unknown mode")
	}

	curState.Bright = req.Bright
	curState.Speed = req.Speed
	if persist {
		_ = saveStateLocked()
	}
	return nil
}

func handleLEDBright(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Bright int `json:"bright"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Bright < 1 {
		req.Bright = 1
	} else if req.Bright > 100 {
		req.Bright = 100
	}

	mu.Lock()
	defer mu.Unlock()
	curState.Bright = req.Bright
	_ = saveStateLocked()
	if curState.Mode != "" && curState.Mode != "alexa" && curState.Mode != "off" {
		if curState.Coexist {
			runCmd("ledctrl", "-b", strconv.Itoa(req.Bright))
		} else {
			_ = applyLEDLocked(ledReq{
				Mode:   curState.Mode,
				Colors: curState.Colors,
				Bright: req.Bright,
				Speed:  curState.Speed,
			}, false)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "bright": req.Bright})
}

func handlePresetSave(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req UserPreset
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || len(req.Colors) == 0 {
		http.Error(w, "name and colors required", http.StatusBadRequest)
		return
	}
	if req.Mode == "" {
		req.Mode = "gradient"
	}
	if req.Bright <= 0 || req.Bright > 100 {
		req.Bright = 80
	}
	if req.Speed <= 0 || req.Speed > 100 {
		req.Speed = 35
	}

	mu.Lock()
	replaced := false
	for i, p := range curState.Presets {
		if p.Name == req.Name {
			curState.Presets[i] = req
			replaced = true
			break
		}
	}
	if !replaced {
		curState.Presets = append(curState.Presets, req)
	}
	_ = saveStateLocked()
	presets := append([]UserPreset(nil), curState.Presets...)
	mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "presets": presets})
}

func handlePresetDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	mu.Lock()
	out := make([]UserPreset, 0, len(curState.Presets))
	for _, p := range curState.Presets {
		if p.Name != req.Name {
			out = append(out, p)
		}
	}
	curState.Presets = out
	_ = saveStateLocked()
	mu.Unlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "presets": out})
}

func handleLED(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req ledReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	mu.Lock()
	defer mu.Unlock()
	if err := applyLEDLocked(req, true); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"ok": "true", "mode": curState.Mode})
}

func readMemMB() (int, int) {
	b, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0
	}
	var total, avail, free int
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		v, _ := strconv.Atoi(f[1])
		switch f[0] {
		case "MemTotal:":
			total = v / 1024
		case "MemAvailable:":
			avail = v / 1024
		case "MemFree:":
			free = v / 1024
		}
	}
	if avail == 0 {
		avail = free
	}
	return avail, total
}

func extractMapDBField(data []byte, key string) string {
	kb := []byte(key)
	wantCol0 := byte(len(kb)*2 + 13)
	idx := 0
	for {
		pos := bytes.Index(data[idx:], kb)
		if pos < 0 {
			return ""
		}
		abs := idx + pos
		if abs >= 2 && data[abs-2] == wantCol0 {
			col1 := int(data[abs-1])
			if col1 >= 12 {
				vLen := (col1 - 12) / 2
				start := abs + len(kb)
				if start+vLen <= len(data) {
					return strings.TrimSpace(string(data[start : start+vLen]))
				}
			}
		}
		idx = abs + len(kb)
	}
}

func parseWpaStatus() map[string]string {
	res := map[string]string{}
	out := runCmd("wpa_cli", "-i", "wlan0", "status")
	for _, line := range strings.Split(out, "\n") {
		if eq := strings.IndexByte(line, '='); eq > 0 {
			res[strings.TrimSpace(line[:eq])] = strings.TrimSpace(line[eq+1:])
		}
	}
	sigOut := runCmd("wpa_cli", "-i", "wlan0", "signal_poll")
	for _, line := range strings.Split(sigOut, "\n") {
		if eq := strings.IndexByte(line, '='); eq > 0 {
			k := strings.TrimSpace(line[:eq])
			if k == "RSSI" || k == "LINKSPEED" {
				res[strings.ToLower(k)] = strings.TrimSpace(line[eq+1:])
			}
		}
	}
	return res
}

func handleDeviceInfo(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	account := map[string]string{}
	if db, err := os.ReadFile("/data/ace/kvstorage/map.db"); err == nil {
		if v := extractMapDBField(db, "user_name"); v != "" {
			account["user_name"] = v
		}
		if v := extractMapDBField(db, "reg_device_name"); v != "" {
			account["device_name"] = v
		}
		if v := extractMapDBField(db, "country_of_residence"); v != "" {
			account["country"] = v
		}
		if v := extractMapDBField(db, "reg_country_code"); v != "" {
			account["region"] = v
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"serial":  runCmd("getprop", "ro.serialno"),
		"model":   runCmd("getprop", "ro.product.model"),
		"device":  runCmd("getprop", "ro.product.fos5_fos6_ab_name"),
		"fireos":  runCmd("getprop", "ro.build.version.name"),
		"account": account,
		"wifi":    parseWpaStatus(),
	})
}

func handleWifiScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	runCmd("wpa_cli", "-i", "wlan0", "scan")
	time.Sleep(1200 * time.Millisecond)
	out := runCmd("wpa_cli", "-i", "wlan0", "scan_results")
	type wifiAP struct {
		BSSID  string `json:"bssid"`
		Freq   string `json:"freq"`
		Signal int    `json:"signal"`
		Flags  string `json:"flags"`
		SSID   string `json:"ssid"`
	}
	seen := map[string]bool{}
	var aps []wifiAP
	for i, line := range strings.Split(out, "\n") {
		if i == 0 || strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 5 {
			continue
		}
		ssid := strings.TrimSpace(fields[4])
		if ssid == "" || seen[ssid] {
			continue
		}
		seen[ssid] = true
		sig, _ := strconv.Atoi(strings.TrimSpace(fields[2]))
		aps = append(aps, wifiAP{
			BSSID:  strings.TrimSpace(fields[0]),
			Freq:   strings.TrimSpace(fields[1]),
			Signal: sig,
			Flags:  strings.TrimSpace(fields[3]),
			SSID:   ssid,
		})
	}
	sort.Slice(aps, func(i, j int) bool { return aps[i].Signal > aps[j].Signal })
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"networks": aps})
}

func handleWifiSaved(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	out := runCmd("wpa_cli", "-i", "wlan0", "list_networks")
	type savedNet struct {
		ID    string `json:"id"`
		SSID  string `json:"ssid"`
		Flags string `json:"flags"`
	}
	var list []savedNet
	for i, line := range strings.Split(out, "\n") {
		if i == 0 || strings.TrimSpace(line) == "" {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 2 {
			continue
		}
		flags := ""
		if len(fields) >= 4 {
			flags = strings.TrimSpace(fields[3])
		}
		list = append(list, savedNet{
			ID:    strings.TrimSpace(fields[0]),
			SSID:  strings.TrimSpace(fields[1]),
			Flags: flags,
		})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"saved": list})
}

func safeWpaString(s string) bool {
	return !strings.ContainsAny(s, "\"\n\r\t\\")
}

func handleWifiConnect(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID   string `json:"id"`
		SSID string `json:"ssid"`
		PSK  string `json:"psk"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	id := strings.TrimSpace(req.ID)
	if id != "" {
		if _, err := strconv.Atoi(id); err != nil {
			http.Error(w, "invalid network id", http.StatusBadRequest)
			return
		}
		runCmd("wpa_cli", "-i", "wlan0", "select_network", id)
		runCmd("wpa_cli", "-i", "wlan0", "save_config")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "id": id})
		return
	}
	ssid := strings.TrimSpace(req.SSID)
	if ssid == "" || !safeWpaString(ssid) || !safeWpaString(req.PSK) {
		http.Error(w, "invalid ssid or password", http.StatusBadRequest)
		return
	}
	newID := strings.TrimSpace(runCmd("wpa_cli", "-i", "wlan0", "add_network"))
	if _, err := strconv.Atoi(newID); err != nil {
		http.Error(w, "add_network failed: "+newID, http.StatusInternalServerError)
		return
	}
	runCmd("wpa_cli", "-i", "wlan0", "set_network", newID, "ssid", `"`+ssid+`"`)
	if req.PSK != "" {
		runCmd("wpa_cli", "-i", "wlan0", "set_network", newID, "psk", `"`+req.PSK+`"`)
	} else {
		runCmd("wpa_cli", "-i", "wlan0", "set_network", newID, "key_mgmt", "NONE")
	}
	runCmd("wpa_cli", "-i", "wlan0", "enable_network", newID)
	runCmd("wpa_cli", "-i", "wlan0", "select_network", newID)
	runCmd("wpa_cli", "-i", "wlan0", "save_config")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "id": newID, "ssid": ssid})
}

func handleWifiRemove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if _, err := strconv.Atoi(req.ID); err != nil {
		http.Error(w, "invalid id", http.StatusBadRequest)
		return
	}
	runCmd("wpa_cli", "-i", "wlan0", "remove_network", req.ID)
	runCmd("wpa_cli", "-i", "wlan0", "save_config")
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func handleStatus(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	st := curState
	st.Colors = append([]string(nil), curState.Colors...)
	mu.Unlock()
	luxBytes, _ := os.ReadFile(luxPath)
	upBytes, _ := os.ReadFile("/proc/uptime")
	upSec := 0.0
	if f := strings.Fields(string(upBytes)); len(f) > 0 {
		upSec, _ = strconv.ParseFloat(f[0], 64)
	}
	avail, total := readMemMB()
	frameMu.RLock()
	hs := hostStats
	frameMu.RUnlock()
	resp := map[string]any{
		"mode":          st.Mode,
		"colors":        st.Colors,
		"solid_color":   st.SolidColor,
		"bright":        st.Bright,
		"speed":         st.Speed,
		"coexist":       st.Coexist,
		"presets":       st.Presets,
		"host_stats":    hs,
		"system_theme":  st.SystemTheme,
		"lux":           strings.TrimSpace(string(luxBytes)),
		"uptime_min":    int(upSec / 60),
		"mem_avail_mb":  avail,
		"mem_total_mb":  total,
		"ledcontroller": runCmd("getprop", "init.svc.ledcontroller"),
		"puffin":        runCmd("getprop", "init.svc.puffin"),
		"ace_otad":      runCmd("getprop", "init.svc.ace_otad"),
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

func handleService(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req svcReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.Action == "reboot" {
		w.WriteHeader(http.StatusOK)
		go func() { time.Sleep(300 * time.Millisecond); runCmd("reboot") }()
		return
	}
	allowed := map[string]bool{"ledcontroller": true, "puffin": true, "ace_otad": true, "btmanagerd": true}
	if !allowed[req.Service] || (req.Action != "start" && req.Action != "stop") {
		http.Error(w, "not allowed", http.StatusBadRequest)
		return
	}
	if req.Service == "ledcontroller" && req.Action == "start" {
		mu.Lock()
		stopAnimLocked()
		curState.Mode = "alexa"
		_ = saveStateLocked()
		mu.Unlock()
	}
	runCmd(req.Action, req.Service)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{"ok": "true"})
}

func hasOrigBackup() bool {
	entries, err := os.ReadDir(origDir)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".animation") {
			return true
		}
	}
	return false
}

func ensureOrigBackup() error {
	if hasOrigBackup() {
		return nil
	}
	if err := os.MkdirAll(origDir, 0755); err != nil {
		return err
	}
	entries, err := os.ReadDir(ledResDir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".animation") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(ledResDir, e.Name()))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(origDir, e.Name()), data, 0644); err != nil {
			return err
		}
	}
	return nil
}

func withRootRW(fn func() error) error {
	if out, err := exec.Command("mount", "-o", "rw,remount", "/").CombinedOutput(); err != nil {
		return fmt.Errorf("remount rw failed: %v (%s)", err, strings.TrimSpace(string(out)))
	}
	fnErr := fn()
	_ = exec.Command("sync").Run()
	if out, err := exec.Command("mount", "-o", "ro,remount", "/").CombinedOutput(); err != nil {
		if fnErr == nil {
			return fmt.Errorf("remount ro failed: %v (%s)", err, strings.TrimSpace(string(out)))
		}
	}
	return fnErr
}

func installSystemFile(dst string, data []byte) error {
	if err := os.WriteFile(dst, data, 0644); err != nil {
		return err
	}
	if err := os.Chmod(dst, 0644); err != nil {
		return err
	}
	if err := os.Chown(dst, 0, 0); err != nil {
		return err
	}
	_ = exec.Command("chcon", "u:object_r:system_file:s0", dst).Run()
	return nil
}

func recolorToken(tok string, pri, sec [3]int, twoColor bool) string {
	trimmed := strings.TrimSpace(tok)
	if len(trimmed) == 3 {
		if trimmed == "000" {
			return tok
		}
		r4, e1 := strconv.ParseInt(trimmed[0:1], 16, 8)
		g4, e2 := strconv.ParseInt(trimmed[1:2], 16, 8)
		b4, e3 := strconv.ParseInt(trimmed[2:3], 16, 8)
		if e1 != nil || e2 != nil || e3 != nil {
			return tok
		}
		if r4 == 0 && g4 == 0 && b4 == 0 {
			return "000"
		}

		target := pri
		if twoColor {
			isSec := (r4 >= 2 && g4 >= 8) || (g4 >= 12) || (g4 > b4) || (r4 > b4)
			if isSec {
				target = sec
			}
		}

		maxC := r4
		if g4 > maxC {
			maxC = g4
		}
		if b4 > maxC {
			maxC = b4
		}
		lum := float64(maxC) / 15.0

		nr := clamp4(int(math.Round(float64(target[0]) / 255.0 * 15.0 * lum)))
		ng := clamp4(int(math.Round(float64(target[1]) / 255.0 * 15.0 * lum)))
		nb := clamp4(int(math.Round(float64(target[2]) / 255.0 * 15.0 * lum)))

		if nr == 0 && ng == 0 && nb == 0 && (target[0] > 0 || target[1] > 0 || target[2] > 0) {
			if target[0] >= target[1] && target[0] >= target[2] {
				nr = 1
			} else if target[1] >= target[0] && target[1] >= target[2] {
				ng = 1
			} else {
				nb = 1
			}
		}
		return fmt.Sprintf("%X%X%X", nr, ng, nb)
	}

	if len(trimmed) == 6 {
		if trimmed == "000000" {
			return tok
		}
		r8, e1 := strconv.ParseInt(trimmed[0:2], 16, 16)
		g8, e2 := strconv.ParseInt(trimmed[2:4], 16, 16)
		b8, e3 := strconv.ParseInt(trimmed[4:6], 16, 16)
		if e1 != nil || e2 != nil || e3 != nil {
			return tok
		}
		if r8 == 0 && g8 == 0 && b8 == 0 {
			return "000000"
		}

		target := pri
		if twoColor {
			isSec := (r8 >= 32 && g8 >= 128) || (g8 >= 192) || (g8 > b8) || (r8 > b8)
			if isSec {
				target = sec
			}
		}

		maxC := r8
		if g8 > maxC {
			maxC = g8
		}
		if b8 > maxC {
			maxC = b8
		}
		lum := float64(maxC) / 255.0

		nr := clampByte(int(math.Round(float64(target[0]) * lum)))
		ng := clampByte(int(math.Round(float64(target[1]) * lum)))
		nb := clampByte(int(math.Round(float64(target[2]) * lum)))

		if nr == 0 && ng == 0 && nb == 0 && (target[0] > 0 || target[1] > 0 || target[2] > 0) {
			if target[0] >= target[1] && target[0] >= target[2] {
				nr = 1
			} else if target[1] >= target[0] && target[1] >= target[2] {
				ng = 1
			} else {
				nb = 1
			}
		}
		return fmt.Sprintf("%02X%02X%02X", nr, ng, nb)
	}

	return tok
}

func recolorAnimContent(content string, pri, sec [3]int, twoColor bool) string {
	lines := strings.Split(content, "\n")
	for i, line := range lines {
		tr := strings.TrimSpace(line)
		if tr == "" || tr == "loop" || strings.HasPrefix(tr, "#") {
			continue
		}
		colon := strings.IndexByte(line, ':')
		if colon < 0 {
			continue
		}
		dur := line[:colon]
		rest := line[colon+1:]
		leds := strings.Split(rest, ",")
		for j, tok := range leds {
			leds[j] = recolorToken(tok, pri, sec, twoColor)
		}
		lines[i] = dur + ":" + strings.Join(leds, ",")
	}
	return strings.Join(lines, "\n")
}

func collectSystemGroups() (volumeFiles, alexaFiles, bootFiles []string) {
	volumeFiles = append(volumeFiles, "volume.animation")
	for i := 1; i <= 30; i++ {
		volumeFiles = append(volumeFiles, fmt.Sprintf("volume_step-%02d.animation", i))
	}

	alexaFiles = []string{
		"active-start.animation",
		"active-on.animation",
		"active-thinking.animation",
		"active-talking.animation",
		"active-end.animation",
		"active_start.animation",
		"active_on.animation",
		"active_thinking.animation",
		"active_end.animation",
		"_active.animation",
		"_active-point.animation",
		"_active-no-point.animation",
		"_thinking.animation",
		"_point-and-hear.animation",
		"ntt-listening.animation",
		"deep-thinking.animation",
		"alexa_wake-up.animation",
		"alexa_active.animation",
		"alexa_thinking.animation",
		"alexa_user-talking.animation",
		"alexa_point-at-user.animation",
		"alexa_back-to-ready.animation",
	}
	if entries, err := os.ReadDir(origDir); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".animation") {
				continue
			}
			if strings.HasPrefix(e.Name(), "dialog-") || strings.HasPrefix(e.Name(), "ca-active-") {
				alexaFiles = append(alexaFiles, e.Name())
			}
		}
	}

	bootFiles = []string{
		"boot_0.animation",
		"boot_1.animation",
		"boot_2.animation",
		"boot_3.animation",
		"boot_success.animation",
		"_start-up.animation",
		"anim_start_phase1.animation",
		"anim_start_phase2.animation",
		"anim_start_phase3.animation",
	}
	return
}

func handleSystemThemeGet(w http.ResponseWriter, r *http.Request) {
	mu.Lock()
	th := curState.SystemTheme
	mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"theme":      th,
		"has_backup": hasOrigBackup(),
	})
}

func handleSystemThemeApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req SystemTheme
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	volRGB, err := parseOneColor(req.Volume)
	if err != nil {
		http.Error(w, "volume: "+err.Error(), http.StatusBadRequest)
		return
	}
	alxPriRGB, err := parseOneColor(req.AlexaPrimary)
	if err != nil {
		http.Error(w, "alexa_primary: "+err.Error(), http.StatusBadRequest)
		return
	}
	alxSecRGB, err := parseOneColor(req.AlexaSecond)
	if err != nil {
		http.Error(w, "alexa_secondary: "+err.Error(), http.StatusBadRequest)
		return
	}
	bootPriRGB, err := parseOneColor(req.BootPrimary)
	if err != nil {
		http.Error(w, "boot_primary: "+err.Error(), http.StatusBadRequest)
		return
	}
	bootSecRGB, err := parseOneColor(req.BootSecond)
	if err != nil {
		http.Error(w, "boot_secondary: "+err.Error(), http.StatusBadRequest)
		return
	}

	req.Volume, _ = normalizeHex(req.Volume)
	req.AlexaPrimary, _ = normalizeHex(req.AlexaPrimary)
	req.AlexaSecond, _ = normalizeHex(req.AlexaSecond)
	req.BootPrimary, _ = normalizeHex(req.BootPrimary)
	req.BootSecond, _ = normalizeHex(req.BootSecond)

	mu.Lock()
	defer mu.Unlock()

	if err := ensureOrigBackup(); err != nil {
		http.Error(w, "backup failed: "+err.Error(), http.StatusInternalServerError)
		return
	}

	volFiles, alxFiles, bootFiles := collectSystemGroups()
	err = withRootRW(func() error {
		applyGroup := func(files []string, pri, sec [3]int, twoColor bool) error {
			for _, name := range files {
				src := filepath.Join(origDir, name)
				raw, err := os.ReadFile(src)
				if err != nil {
					if os.IsNotExist(err) {
						continue
					}
					return err
				}
				recolored := recolorAnimContent(string(raw), pri, sec, twoColor)
				if err := installSystemFile(filepath.Join(ledResDir, name), []byte(recolored)); err != nil {
					return err
				}
			}
			return nil
		}
		if err := applyGroup(volFiles, volRGB, volRGB, false); err != nil {
			return err
		}
		if err := applyGroup(alxFiles, alxPriRGB, alxSecRGB, true); err != nil {
			return err
		}
		return applyGroup(bootFiles, bootPriRGB, bootSecRGB, true)
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	runCmd("stop", "ledcontroller")
	runCmd("start", "ledcontroller")

	curState.SystemTheme = req
	_ = saveStateLocked()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "theme": req})
}

func handleSystemThemePreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req previewReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	p := strings.TrimSpace(req.Pattern)
	if p == "" || p == "clear" {
		mu.Lock()
		stopAnimLocked()
		if curState.Mode == "preview" {
			_ = writeFrame(strings.Repeat("000000", 12))
			curState.Mode = "alexa"
			runCmd("start", "ledcontroller")
		}
		mu.Unlock()
		out := runCmd("ledctrl", "-c")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "output": out})
		return
	}
	if !patternRe.MatchString(p) {
		http.Error(w, "invalid pattern", http.StatusBadRequest)
		return
	}
	mu.Lock()
	stopAnimLocked()
	if runCmd("getprop", "init.svc.ledcontroller") != "running" {
		runCmd("start", "ledcontroller")
		time.Sleep(500 * time.Millisecond)
	}
	mu.Unlock()

	out := runCmd("ledctrl", "-s", p)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "pattern": p, "output": out})
}

func handleSystemThemeRestore(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	mu.Lock()
	defer mu.Unlock()

	if !hasOrigBackup() {
		http.Error(w, "no original backup found in "+origDir, http.StatusNotFound)
		return
	}

	err := withRootRW(func() error {
		entries, err := os.ReadDir(origDir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".animation") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(origDir, e.Name()))
			if err != nil {
				return err
			}
			if err := installSystemFile(filepath.Join(ledResDir, e.Name()), raw); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	runCmd("stop", "ledcontroller")
	runCmd("start", "ledcontroller")

	curState.SystemTheme = defaultTheme
	_ = saveStateLocked()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "theme": defaultTheme})
}

type animFrame struct {
	DurationMs int      `json:"durationMs"`
	LEDs       []string `json:"leds"`
}

type parsedAnim struct {
	LoopIndex int         `json:"loopIndex"`
	Frames    []animFrame `json:"frames"`
}

func expandLEDToHex6(tok string) (string, error) {
	t := strings.TrimSpace(tok)
	if len(t) == 3 {
		for i := 0; i < 3; i++ {
			if _, err := strconv.ParseInt(t[i:i+1], 16, 8); err != nil {
				return "", fmt.Errorf("invalid 3-digit hex: %s", tok)
			}
		}
		return strings.ToLower(fmt.Sprintf("#%c%c%c%c%c%c", t[0], t[0], t[1], t[1], t[2], t[2])), nil
	}
	if len(t) == 6 {
		for i := 0; i < 6; i += 2 {
			if _, err := strconv.ParseInt(t[i:i+2], 16, 16); err != nil {
				return "", fmt.Errorf("invalid 6-digit hex: %s", tok)
			}
		}
		return "#" + strings.ToLower(t), nil
	}
	return "", fmt.Errorf("invalid LED token length: %s", tok)
}

func parseAnimationText(raw string, strict bool) (parsedAnim, error) {
	res := parsedAnim{LoopIndex: -1, Frames: []animFrame{}}
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	for lineNo, line := range lines {
		tr := strings.TrimSpace(line)
		if tr == "" || strings.HasPrefix(tr, "#") {
			continue
		}
		if tr == "loop" {
			if res.LoopIndex < 0 {
				res.LoopIndex = len(res.Frames)
			}
			continue
		}
		colon := strings.IndexByte(tr, ':')
		if colon < 0 {
			if strict {
				return res, fmt.Errorf("line %d: missing ':'", lineNo+1)
			}
			continue
		}
		dur, err := strconv.Atoi(strings.TrimSpace(tr[:colon]))
		if err != nil || dur < 0 {
			if strict {
				return res, fmt.Errorf("line %d: invalid duration", lineNo+1)
			}
			continue
		}
		parts := strings.Split(tr[colon+1:], ",")
		if strict && len(parts) != 12 {
			return res, fmt.Errorf("line %d: expected 12 LEDs, got %d", lineNo+1, len(parts))
		}
		leds := make([]string, 0, len(parts))
		for _, p := range parts {
			hex6, err := expandLEDToHex6(p)
			if err != nil {
				if strict {
					return res, fmt.Errorf("line %d: %v", lineNo+1, err)
				}
				hex6 = "#000000"
			}
			leds = append(leds, hex6)
		}
		for len(leds) < 12 {
			leds = append(leds, "#000000")
		}
		res.Frames = append(res.Frames, animFrame{DurationMs: dur, LEDs: leds[:12]})
	}
	if strict && len(res.Frames) == 0 {
		return res, fmt.Errorf("animation has no frames")
	}
	return res, nil
}

func handleAnimationsList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "GET only", http.StatusMethodNotAllowed)
		return
	}
	entries, err := os.ReadDir(ledResDir)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	type animItem struct {
		Name     string `json:"name"`
		Modified bool   `json:"modified"`
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".animation") {
			names = append(names, strings.TrimSuffix(e.Name(), ".animation"))
		}
	}
	sort.Strings(names)
	items := make([]animItem, 0, len(names))
	for _, n := range names {
		mod := false
		origBytes, err1 := os.ReadFile(filepath.Join(origDir, n+".animation"))
		curBytes, err2 := os.ReadFile(filepath.Join(ledResDir, n+".animation"))
		if err1 == nil && err2 == nil && !bytes.Equal(origBytes, curBytes) {
			mod = true
		}
		items = append(items, animItem{Name: n, Modified: mod})
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"count":      len(items),
		"animations": items,
	})
}

func handleAnimationsPreviewRaw(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Raw string `json:"raw"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	parsed, err := parseAnimationText(req.Raw, true)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	mu.Lock()
	stopAnimLocked()
	curState.Mode = "preview"
	runCmd("stop", "ledcontroller")
	ch := make(chan struct{})
	stopCh = ch
	mu.Unlock()

	go func() {
		idx := 0
		for {
			if idx >= len(parsed.Frames) {
				if parsed.LoopIndex >= 0 && parsed.LoopIndex < len(parsed.Frames) {
					idx = parsed.LoopIndex
				} else {
					return
				}
			}
			fr := parsed.Frames[idx]
			var sb strings.Builder
			for _, c := range fr.LEDs {
				sb.WriteString(strings.TrimPrefix(c, "#"))
			}
			_ = writeFrame(sb.String())
			dur := fr.DurationMs
			if dur < 10 {
				dur = 10
			}
			select {
			case <-ch:
				return
			case <-time.After(time.Duration(dur) * time.Millisecond):
			}
			idx++
		}
	}()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "frames": len(parsed.Frames)})
}

func handleAnimationsDispatch(w http.ResponseWriter, r *http.Request) {
	sub := strings.TrimPrefix(r.URL.Path, "/api/animations/")
	sub = strings.Trim(sub, "/")
	if sub == "" {
		handleAnimationsList(w, r)
		return
	}
	if sub == "preview-raw" {
		handleAnimationsPreviewRaw(w, r)
		return
	}
	parts := strings.Split(sub, "/")
	if len(parts) > 2 {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}
	name := strings.TrimSuffix(parts[0], ".animation")
	if !patternRe.MatchString(name) {
		http.Error(w, "invalid animation name", http.StatusBadRequest)
		return
	}
	fileName := name + ".animation"
	sysPath := filepath.Join(ledResDir, fileName)
	origPath := filepath.Join(origDir, fileName)

	if len(parts) == 1 {
		if r.Method != http.MethodGet {
			http.Error(w, "GET only", http.StatusMethodNotAllowed)
			return
		}
		rawBytes, err := os.ReadFile(sysPath)
		if err != nil {
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		rawStr := string(rawBytes)
		origStr := rawStr
		modified := false
		if ob, err := os.ReadFile(origPath); err == nil {
			origStr = string(ob)
			modified = !bytes.Equal(ob, rawBytes)
		}
		parsed, _ := parseAnimationText(rawStr, false)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"name":      name,
			"raw":       rawStr,
			"orig_raw":  origStr,
			"modified":  modified,
			"loopIndex": parsed.LoopIndex,
			"frames":    parsed.Frames,
		})
		return
	}

	action := parts[1]
	if r.Method != http.MethodPost {
		http.Error(w, "POST only", http.StatusMethodNotAllowed)
		return
	}

	switch action {
	case "preview":
		mu.Lock()
		stopAnimLocked()
		if runCmd("getprop", "init.svc.ledcontroller") != "running" {
			runCmd("start", "ledcontroller")
			time.Sleep(500 * time.Millisecond)
		}
		mu.Unlock()
		out := runCmd("ledctrl", "-s", name)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "pattern": name, "output": out})

	case "save":
		var req struct {
			Raw string `json:"raw"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if _, err := parseAnimationText(req.Raw, true); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if err := ensureOrigBackup(); err != nil {
			http.Error(w, "backup failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		if _, err := os.Stat(origPath); os.IsNotExist(err) {
			if cur, err := os.ReadFile(sysPath); err == nil {
				_ = os.WriteFile(origPath, cur, 0644)
			}
		}
		if err := withRootRW(func() error {
			return installSystemFile(sysPath, []byte(req.Raw))
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		runCmd("stop", "ledcontroller")
		runCmd("start", "ledcontroller")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "name": name})

	case "restore":
		mu.Lock()
		defer mu.Unlock()
		origBytes, err := os.ReadFile(origPath)
		if err != nil {
			http.Error(w, "original backup not found", http.StatusNotFound)
			return
		}
		if err := withRootRW(func() error {
			return installSystemFile(sysPath, origBytes)
		}); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		runCmd("stop", "ledcontroller")
		runCmd("start", "ledcontroller")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "name": name, "raw": string(origBytes)})

	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
	}
}

func main() {
	port := "8080"
	if p := os.Getenv("PORT"); p != "" {
		port = p
	}
	ensureFirewall(port)
	go func() {
		for _, d := range []time.Duration{15 * time.Second, 30 * time.Second} {
			time.Sleep(d)
			ensureFirewall(port)
		}
	}()

	loadState()
	mu.Lock()
	savedMode := curState.Mode
	if savedMode != "" && savedMode != "alexa" {
		_ = applyLEDLocked(ledReq{
			Mode:   savedMode,
			Colors: curState.Colors,
			Bright: curState.Bright,
			Speed:  curState.Speed,
		}, false)
		// Re-assert static modes once after boot in case ledcontroller raced at startup
		if savedMode == "solid" || savedMode == "per-led" || savedMode == "exact" || savedMode == "gradient" || savedMode == "off" {
			go func(m string, cols []string, br, sp int) {
				time.Sleep(3 * time.Second)
				mu.Lock()
				if curState.Mode == m {
					_ = applyLEDLocked(ledReq{Mode: m, Colors: cols, Bright: br, Speed: sp}, false)
				}
				mu.Unlock()
			}(savedMode, append([]string(nil), curState.Colors...), curState.Bright, curState.Speed)
		}
	}
	mu.Unlock()

	go watchButtons()
	go startVisualizerUDP()

	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(indexHTML))
	})
	http.HandleFunc("/api/led", handleLED)
	http.HandleFunc("/api/led/bright", handleLEDBright)
	http.HandleFunc("/api/led/stream", handleLEDStream)
	http.HandleFunc("/api/presets/save", handlePresetSave)
	http.HandleFunc("/api/presets/delete", handlePresetDelete)
	http.HandleFunc("/api/host-stats", handleHostStats)
	http.HandleFunc("/api/music/events", handleMusicEvents)
	http.HandleFunc("/api/status", handleStatus)
	http.HandleFunc("/api/device", handleDeviceInfo)
	http.HandleFunc("/api/wifi/scan", handleWifiScan)
	http.HandleFunc("/api/wifi/saved", handleWifiSaved)
	http.HandleFunc("/api/wifi/connect", handleWifiConnect)
	http.HandleFunc("/api/wifi/remove", handleWifiRemove)
	http.HandleFunc("/api/service", handleService)
	http.HandleFunc("/api/system-theme", handleSystemThemeGet)
	http.HandleFunc("/api/system-theme/apply", handleSystemThemeApply)
	http.HandleFunc("/api/system-theme/preview", handleSystemThemePreview)
	http.HandleFunc("/api/system-theme/restore", handleSystemThemeRestore)
	http.HandleFunc("/api/animations", handleAnimationsList)
	http.HandleFunc("/api/animations/", handleAnimationsDispatch)

	fmt.Println("Echo Dot Web UI listening on :" + port)
	if err := http.ListenAndServe(":"+port, nil); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

const indexHTML = `<!doctype html>
<html lang="en"><head>
<meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Echo Dot Control</title>
<style>
*{box-sizing:border-box;font-family:system-ui,-apple-system,sans-serif}
body{margin:0;min-height:100vh;background:radial-gradient(circle at top left,#1c2541,#0b132b 65%);color:#eef2ff;padding:14px}
.dash{width:100%;max-width:1680px;margin:0 auto;min-height:calc(100vh - 28px);display:grid;grid-template-columns:340px 1fr 1.15fr;grid-template-rows:auto 1fr;gap:14px}
.topbar{grid-column:1 / -1;display:flex;flex-wrap:wrap;align-items:center;justify-content:space-between;gap:12px}
.top-left{display:flex;flex-direction:column;gap:2px}
.col{display:flex;flex-direction:column;gap:14px;min-height:0}
.card{background:rgba(255,255,255,.07);backdrop-filter:blur(14px);border:1px solid rgba(255,255,255,.13);border-radius:16px;padding:15px;display:flex;flex-direction:column}
.card.grow{flex:1;min-height:0}
h1{margin:0;font-size:1.25rem} h2{margin:0 0 10px;font-size:.98rem;opacity:.92;letter-spacing:.2px}
.sub{font-size:.8rem;opacity:.72}
.row{display:flex;gap:8px;flex-wrap:wrap;align-items:center}
button{border:0;border-radius:10px;padding:8px 11px;background:rgba(255,255,255,.13);color:#fff;font-weight:600;font-size:.84rem;cursor:pointer;flex:1;min-width:76px;transition:background .15s}
button:hover{background:rgba(255,255,255,.22)} button.pri{background:#5bc0be;color:#081c24} button.pri:hover{background:#72d2d0} button.dng{background:#e63946}
button.active{outline:2px solid #fff;box-shadow:0 0 12px rgba(91,192,190,.6)}
button.sm{flex:0 0 auto;min-width:auto;padding:6px 10px;font-size:.78rem}
.swatches{display:grid;grid-template-columns:repeat(auto-fill,minmax(92px,1fr));gap:8px;margin-bottom:10px}
.swatch{display:flex;align-items:center;gap:6px;background:rgba(0,0,0,.25);padding:5px 7px;border-radius:10px}
.swatch span{font-size:.75rem;opacity:.7;min-width:18px}
.swatch input[type=color],.sysrow input[type=color]{width:30px;height:26px;border:0;border-radius:7px;background:none;cursor:pointer;padding:0}
.swatch .del{border:0;background:transparent;color:#fda4af;font-size:1rem;cursor:pointer;padding:0 4px;min-width:auto;flex:0}
.grad-bar{height:12px;border-radius:8px;margin-bottom:10px;border:1px solid rgba(255,255,255,.18)}
.sysgrid{display:flex;flex-direction:column;gap:8px;margin-bottom:10px}
.sysrow{display:flex;align-items:center;justify-content:space-between;background:rgba(0,0,0,.22);padding:7px 10px;border-radius:10px;font-size:.84rem}
.syspick{display:flex;align-items:center;gap:8px}
input[type=range]{width:100%;accent-color:#5bc0be}
label{display:block;font-size:.82rem;margin:8px 0 3px;opacity:.85}
.stat{display:flex;flex-wrap:wrap;gap:8px;font-size:.8rem}
.pill{background:rgba(0,0,0,.28);padding:6px 10px;border-radius:9px;border:1px solid rgba(255,255,255,.08)}
.msg{font-size:.78rem;margin-top:6px;opacity:.85;min-height:1.1em}
.ring-wrap{display:flex;flex-direction:column;justify-content:center;align-items:center;padding:10px 0}
.ring-svg{width:210px;height:210px;filter:drop-shadow(0 10px 24px rgba(0,0,0,.55))}
.inp{width:100%;padding:8px 10px;border-radius:10px;border:1px solid rgba(255,255,255,.16);background:rgba(0,0,0,.28);color:#fff;font-size:.85rem;outline:none}
.anim-list{flex:1;min-height:180px;max-height:360px;overflow-y:auto;margin:8px 0;display:grid;grid-template-columns:repeat(auto-fill,minmax(175px,1fr));gap:5px;align-content:start}
.anim-item{display:flex;justify-content:space-between;align-items:center;padding:6px 9px;border-radius:8px;background:rgba(0,0,0,.22);cursor:pointer;font-size:.79rem;gap:6px}
.anim-item span:first-child{overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.anim-item:hover,.anim-item.sel{background:rgba(91,192,190,.24);outline:1px solid rgba(91,192,190,.55)}
.badge{font-size:.66rem;padding:2px 5px;border-radius:5px;background:#f59e0b;color:#111;font-weight:700;flex-shrink:0}
textarea.raw{width:100%;min-height:130px;padding:8px;border-radius:10px;border:1px solid rgba(255,255,255,.16);background:rgba(0,0,0,.35);color:#e2e8f0;font-family:monospace;font-size:.75rem;resize:vertical}
details summary{cursor:pointer;font-size:.83rem;opacity:.85;margin:6px 0}
@media(max-width:1120px){.dash{grid-template-columns:1fr 1fr;grid-template-rows:auto}}
@media(max-width:740px){.dash{grid-template-columns:1fr}}
</style></head><body><div class="dash">
<div class="card topbar">
  <div class="top-left"><h1>Echo Dot 2nd Gen</h1><div class="sub" id="statusLine">Loading status...</div></div>
  <div class="stat" id="stats"></div>
  <div class="row" style="flex:0 0 auto">
    <button class="sm" onclick="svc('puffin','start')">Start Alexa</button>
    <button class="sm" onclick="svc('puffin','stop')">Stop Alexa</button>
    <button class="sm" onclick="svc('ace_otad','stop')">Stop OTA</button>
    <button class="sm dng" onclick="if(confirm('Reboot Echo Dot?'))svc('','reboot')">Reboot</button>
  </div>
</div>

<div class="col">
  <div class="card grow">
    <h2>Live LED Ring Preview</h2>
    <div class="ring-wrap">
      <svg class="ring-svg" viewBox="0 0 220 220" id="ringSvg">
        <defs>
          <radialGradient id="dotBody" cx="50%" cy="45%" r="55%">
            <stop offset="0%" stop-color="#222a42"/>
            <stop offset="75%" stop-color="#111626"/>
            <stop offset="100%" stop-color="#090c16"/>
          </radialGradient>
          <filter id="ledGlow" x="-40%" y="-40%" width="180%" height="180%">
            <feGaussianBlur stdDeviation="5.5"/>
          </filter>
        </defs>
        <circle cx="110" cy="110" r="102" fill="url(#dotBody)" stroke="rgba(255,255,255,.12)" stroke-width="1.5"/>
        <circle cx="110" cy="110" r="83" fill="#0d1220" stroke="rgba(255,255,255,.06)" stroke-width="1"/>
        <g id="ringGlow" filter="url(#ledGlow)"></g>
        <g id="ringLeds"></g>
        <circle cx="110" cy="70" r="4" fill="rgba(255,255,255,.12)"/>
        <circle cx="110" cy="150" r="4" fill="rgba(255,255,255,.12)"/>
        <circle cx="70" cy="110" r="4" fill="rgba(255,255,255,.12)"/>
        <circle cx="150" cy="110" r="4" fill="rgba(255,255,255,.12)"/>
      </svg>
      <div class="row" id="previewBar" style="display:none;margin-top:8px">
        <span class="sub" id="previewLabel" style="margin:0">Browser Preview</span>
        <button class="sm" onclick="stopBrowserPreview()">Back to Live Dot</button>
      </div>
    </div>
    <label>Brightness: <span id="bv">80</span>%</label>
    <input type="range" id="bright" min="5" max="100" value="80" oninput="onBrightInput()">
    <label>Animation Speed: <span id="sv">35</span></label>
    <input type="range" id="speed" min="1" max="100" value="35" oninput="onSpeedInput()">
    <label style="display:flex;align-items:center;gap:8px;cursor:pointer;margin-top:10px">
      <input type="checkbox" id="coexistChk" checked onchange="setCoexist()" style="width:16px;height:16px;accent-color:#5bc0be">
      <span>Coexist w/ Volume &amp; Alexa (Layer 0, flicker-free)</span>
    </label>
    <div class="row" style="margin-top:10px" id="modeBtns">
      <button class="pri" data-mode="solid" onclick="setLed('solid')">Solid (#1)</button>
      <button class="pri" data-mode="per-led" onclick="setLed('exact')">Per-LED</button>
      <button class="pri" data-mode="gradient" onclick="setLed('gradient')">Gradient</button>
      <button class="pri" data-mode="spin" onclick="setLed('spin')">Spin</button>
      <button data-mode="comet" onclick="setLed('comet')">Comet</button>
      <button data-mode="sparkle" onclick="setLed('sparkle')">Sparkle</button>
      <button data-mode="aurora" onclick="setLed('aurora')">Aurora</button>
      <button data-mode="fire" onclick="setLed('fire')">Fire</button>
      <button data-mode="pulse" onclick="setLed('pulse')">Pulse</button>
      <button data-mode="police" onclick="setLed('police')">Police</button>
      <button data-mode="kitt" onclick="setLed('kitt')">K.I.T.T.</button>
      <button data-mode="plasma" onclick="setLed('plasma')">Plasma</button>
      <button data-mode="meteor" onclick="setLed('meteor')">Twin Orbit</button>
      <button data-mode="ripple" onclick="setLed('ripple')">Ripple</button>
      <button data-mode="storm" onclick="setLed('storm')">Storm</button>
      <button data-mode="candle" onclick="setLed('candle')">Candle</button>
      <button data-mode="wipe" onclick="setLed('wipe')">Color Wipe</button>
      <button data-mode="mirror" onclick="setLed('mirror')">Mirror</button>
      <button data-mode="chase" onclick="setLed('chase')">Chase</button>
      <button data-mode="matrix" onclick="setLed('matrix')">Matrix</button>
      <button data-mode="lava" onclick="setLed('lava')">Lava</button>
      <button data-mode="bouncing" onclick="setLed('bouncing')">Bouncing</button>
      <button data-mode="twinkle" onclick="setLed('twinkle')">Twinkle</button>
      <button data-mode="confetti" onclick="setLed('confetti')">Confetti</button>
      <button data-mode="radar" onclick="setLed('radar')">Radar</button>
      <button data-mode="dna" onclick="setLed('dna')">DNA Helix</button>
      <button data-mode="waterfall" onclick="setLed('waterfall')">Waterfall</button>
      <button data-mode="prism" onclick="setLed('prism')">Prism</button>
      <button data-mode="breathe" onclick="setLed('breathe')">Breathe</button>
      <button data-mode="rainbow" onclick="setLed('rainbow')">Rainbow</button>
      <button data-mode="off" onclick="setLed('off')">Off</button>
      <button data-mode="monitor" onclick="setLed('monitor')">Laptop Monitor</button>
      <button data-mode="music" onclick="setLed('music')">Music Progress</button>
      <button data-mode="visualizer" onclick="setLed('visualizer')">Visualizer</button>
      <button data-mode="alexa" onclick="setLed('restore')">Alexa LEDs</button>
    </div>
  </div>
</div>

<div class="col">
  <div class="card">
    <h2>LED Ring Palette (<span id="ccount">3</span>/12)</h2>
    <div class="grad-bar" id="gradBar"></div>
    <div class="swatches" id="swatches"></div>
    <div class="row" style="margin-bottom:8px">
      <button class="sm" onclick="addColor()">+ Add Color</button>
      <button class="sm" onclick="fillTwelve()">Fill 12 LEDs</button>
      <button class="sm" onclick="setPreset(['#5bcefa','#f5a9b8','#ffffff','#f5a9b8'])">Pastel</button>
      <button class="sm" onclick="setPreset(['#ff0080','#7928ca','#00e5ff'])">Cyber</button>
      <button class="sm" onclick="setPreset(['#ff6a00','#ee0979','#7b2cbf'])">Sunset</button>
    </div>
    <div class="sub" style="margin:4px 0 6px">Animated Presets (One-Click)</div>
    <div class="row">
      <button class="sm pri" onclick="animPreset('comet',['#00e5ff','#ff00aa'],50)">Neon Comet</button>
      <button class="sm pri" onclick="animPreset('aurora',['#00ff87','#00e5ff','#7b2cbf','#00b4d8'],35)">Northern Lights</button>
      <button class="sm pri" onclick="animPreset('sparkle',['#ffd166','#06d6a0','#118ab2'],45)">Fireflies</button>
      <button class="sm pri" onclick="animPreset('fire',['#ff4500','#ff8c00','#ffd000'],40)">Campfire</button>
      <button class="sm pri" onclick="animPreset('pulse',['#ff0044','#ff6699'],35)">Heartbeat</button>
      <button class="sm pri" onclick="animPreset('spin',['#ff0080','#7928ca','#00e5ff'],55)">Synthwave</button>
      <button class="sm pri" onclick="animPreset('breathe',['#0077b6','#00b4d8','#90e0ef'],25)">Ocean</button>
      <button class="sm pri" onclick="animPreset('police',['#ff0000','#0044ff'],50)">Police</button>
      <button class="sm pri" onclick="animPreset('kitt',['#ff0022','#ff4400'],55)">K.I.T.T.</button>
      <button class="sm pri" onclick="animPreset('plasma',['#ff00aa','#7b2cbf','#00e5ff'],45)">Plasma</button>
      <button class="sm pri" onclick="animPreset('meteor',['#00e5ff','#ff00aa'],50)">Twin Orbit</button>
      <button class="sm pri" onclick="animPreset('ripple',['#00b4d8','#90e0ef','#0077b6'],45)">Ripple</button>
      <button class="sm pri" onclick="animPreset('plasma',['#39ff14','#00ffaa','#004400'],40)">Toxic</button>
      <button class="sm pri" onclick="animPreset('meteor',['#9d4edd','#ff006e','#3a86ff'],40)">Nebula</button>
      <button class="sm pri" onclick="animPreset('storm',['#0a0f2e','#e0e7ff'],55)">Thunderstorm</button>
      <button class="sm pri" onclick="animPreset('candle',['#ff9e22','#ff6b00'],30)">Candlelight</button>
      <button class="sm pri" onclick="animPreset('wipe',['#ff0080','#00e5ff','#7b2cbf'],45)">Color Wipe</button>
      <button class="sm pri" onclick="animPreset('mirror',['#ff00aa','#00e5ff','#00ff87'],45)">Kaleidoscope</button>
      <button class="sm pri" onclick="animPreset('chase',['#ffd166','#ef476f','#06d6a0'],45)">Marquee</button>
      <button class="sm pri" onclick="animPreset('matrix',['#00ff66','#003311'],50)">Matrix Rain</button>
      <button class="sm pri" onclick="animPreset('lava',['#ff4500','#ff0066','#7b2cbf'],30)">Lava Lamp</button>
      <button class="sm pri" onclick="animPreset('bouncing',['#00e5ff','#ff00aa'],45)">Gravity Bounce</button>
      <button class="sm pri" onclick="animPreset('twinkle',['#fde68a','#a5f3fc','#f9a8d4'],30)">Starlight</button>
      <button class="sm pri" onclick="animPreset('confetti',['#ff0040','#ffff00','#00ff87','#00e5ff','#ff00ff'],50)">Party Confetti</button>
      <button class="sm pri" onclick="animPreset('radar',['#00ff87','#00e5ff'],45)">Sonar Radar</button>
      <button class="sm pri" onclick="animPreset('dna',['#00e5ff','#ff00aa'],45)">DNA Helix</button>
      <button class="sm pri" onclick="animPreset('waterfall',['#00b4d8','#0077b6','#90e0ef'],45)">Waterfall</button>
      <button class="sm pri" onclick="animPreset('prism',['#ff0080','#00ff87','#00e5ff'],40)">Prism</button>
    </div>
    <div class="sub" style="margin:8px 0 6px;display:flex;justify-content:space-between;align-items:center">
      <span>Saved Presets</span>
      <button class="sm" onclick="saveUserPreset()">+ Save Current</button>
    </div>
    <div class="row" id="savedPresets"></div>
  </div>
  <div class="card grow">
    <h2>System Colors (Fire OS Animations)</h2>
    <div class="sysgrid">
      <div class="sysrow"><span>Volume Ring</span><div class="syspick"><input type="color" id="volColor" value="#ffffff"><button class="sm" onclick="previewAnim('volume_step-15')">Preview</button></div></div>
      <div class="sysrow"><span>Alexa (Primary / Highlight)</span><div class="syspick"><input type="color" id="alxPri" value="#0099ff"><input type="color" id="alxSec" value="#2299ff"><button class="sm" onclick="previewAnim('active-thinking')">Preview</button></div></div>
      <div class="sysrow"><span>Boot (Primary / Highlight)</span><div class="syspick"><input type="color" id="bootPri" value="#0033ff"><input type="color" id="bootSec" value="#00ffff"><button class="sm" onclick="previewAnim('boot_0')">Preview</button></div></div>
    </div>
    <div class="row">
      <button class="pri" onclick="applySysTheme()">Apply Theme</button>
      <button onclick="previewAnim('clear')">Clear Preview</button>
      <button class="dng" onclick="restoreSysTheme()">Restore Stock</button>
    </div>
    <div class="msg" id="sysMsg"></div>
  </div>
</div>

<div class="col">
  <div class="card grow">
    <h2>All Animations (<span id="animCount">0</span>)</h2>
    <input class="inp" type="text" id="animSearch" placeholder="Search animations (e.g. active, volume, zzz_rainbow)..." oninput="renderAnimList()">
    <div class="anim-list" id="animList"></div>
    <div id="animEditor" style="display:none;margin-top:8px;border-top:1px solid rgba(255,255,255,.1);padding-top:10px">
      <div class="sub" style="margin-bottom:6px">Selected: <strong id="animSelName"></strong></div>
      <div class="row" style="margin-bottom:8px">
        <button class="pri sm" onclick="previewSavedAnim()">Preview on Dot</button>
        <button class="sm" onclick="previewRawAnim()">Preview Unsaved</button>
        <button class="sm" onclick="stopAllPreview()">Stop</button>
      </div>
      <div class="sysrow" style="margin-bottom:6px">
        <span>Quick Recolor</span>
        <div class="syspick">
          <input type="color" id="qrPri" value="#0099ff" oninput="applyQuickRecolor()">
          <input type="color" id="qrSec" value="#00ffff" oninput="applyQuickRecolor()">
          <span style="font-size:.75rem;opacity:.8" id="qrSpdLbl">1.0x</span>
        </div>
      </div>
      <input type="range" id="qrSpd" min="0.25" max="3" step="0.25" value="1" oninput="qrSpdLbl.textContent=this.value+'x'; applyQuickRecolor()">
      <details style="margin-top:6px">
        <summary>Raw / Keyframe Editor</summary>
        <textarea class="raw" id="animRaw" oninput="onRawInput()"></textarea>
        <div class="msg" id="animValMsg"></div>
      </details>
      <div class="row" style="margin-top:8px">
        <button class="pri" onclick="saveAnim()">Save to Dot</button>
        <button class="dng" onclick="restoreAnim()">Restore Original</button>
      </div>
      <div class="msg" id="animMsg"></div>
    </div>
  </div>
</div>
</div>
<script>
var palette=['#ff00aa','#00e5ff','#7b2cbf'];
var defaults=['#ff0040','#ff7f00','#ffff00','#7fff00','#00ff00','#00ff7f','#00ffff','#007fff','#0000ff','#7f00ff','#ff00ff','#ff007f'];
var hydrated=false, curMode='alexa', brightTimer=null, speedTimer=null, colorTimer=null;
function triggerColorLive(){
  if(curMode==='alexa'||curMode==='off'||curMode==='monitor'||curMode==='music') return;
  clearTimeout(colorTimer);
  var delay=coexistChk.checked?350:120;
  colorTimer=setTimeout(function(){
    var m=(curMode==='per-led')?'exact':curMode;
    setLed(m);
  },delay);
}
function onBrightInput(){
  bv.textContent=bright.value;
  if(curMode==='alexa'||curMode==='off') return;
  clearTimeout(brightTimer);
  brightTimer=setTimeout(function(){
    fetch('/api/led/bright',{method:'POST',headers:{'Content-Type':'application/json'},
      body:JSON.stringify({bright:+bright.value})});
  },80);
}
function onSpeedInput(){
  sv.textContent=speed.value;
  if(curMode==='alexa'||curMode==='off') return;
  clearTimeout(speedTimer);
  var delay=coexistChk.checked?350:120;
  speedTimer=setTimeout(function(){
    var m=(curMode==='per-led')?'exact':curMode;
    setLed(m);
  },delay);
}
function updateGradPreview(){
  if(palette.length===1){ gradBar.style.background=palette[0]; }
  else{ gradBar.style.background='linear-gradient(90deg, '+palette.join(', ')+')'; }
}
function render(){
  ccount.textContent=palette.length;
  swatches.innerHTML='';
  palette.forEach(function(col,i){
    var d=document.createElement('div'); d.className='swatch';
    var s=document.createElement('span'); s.textContent='#'+(i+1);
    var inp=document.createElement('input'); inp.type='color'; inp.value=col;
    inp.oninput=function(){palette[i]=inp.value; updateGradPreview(); triggerColorLive();};
    d.appendChild(s); d.appendChild(inp);
    if(palette.length>1){
      var x=document.createElement('button'); x.className='del'; x.textContent='×';
      x.onclick=function(){palette.splice(i,1); render(); triggerColorLive();};
      d.appendChild(x);
    }
    swatches.appendChild(d);
  });
  updateGradPreview();
}
function markActiveMode(mode){
  document.querySelectorAll('#modeBtns button[data-mode]').forEach(function(b){
    b.classList.toggle('active', b.getAttribute('data-mode')===mode);
  });
}
function addColor(){ if(palette.length<12){ palette.push(defaults[palette.length%defaults.length]); render(); triggerColorLive(); } }
function fillTwelve(){ palette=defaults.slice(); render(); triggerColorLive(); }
function setPreset(list){ palette=list.slice(); render(); triggerColorLive(); }
async function animPreset(mode,list,spd){
  palette=list.slice(); render();
  if(spd){ speed.value=spd; sv.textContent=spd; }
  await setLed(mode);
}
async function setLed(mode){
  await fetch('/api/led',{method:'POST',headers:{'Content-Type':'application/json'},
    body:JSON.stringify({mode:mode,colors:palette,bright:+bright.value,speed:+speed.value,coexist:coexistChk.checked})});
  refresh();
}
async function setCoexist(){
  var d=await (await fetch('/api/status')).json();
  var m=(d.mode==='per-led')?'exact':(d.mode||'aurora');
  await setLed(m);
}
async function applySysTheme(){
  sysMsg.textContent='Applying system animations & restarting ledcontroller...';
  var r=await fetch('/api/system-theme/apply',{method:'POST',headers:{'Content-Type':'application/json'},
    body:JSON.stringify({
      volume:volColor.value,
      alexa_primary:alxPri.value,
      alexa_secondary:alxSec.value,
      boot_primary:bootPri.value,
      boot_secondary:bootSec.value
    })});
  sysMsg.textContent=r.ok?'Theme applied!':'Error: '+(await r.text());
  refresh();
}
async function previewAnim(p){
  await fetch('/api/system-theme/preview',{method:'POST',headers:{'Content-Type':'application/json'},
    body:JSON.stringify({pattern:p})});
  sysMsg.textContent=p==='clear'?'Preview cleared':'Previewing: '+p;
}
async function restoreSysTheme(){
  if(!confirm('Restore stock Fire OS LED animations?')) return;
  sysMsg.textContent='Restoring stock animations...';
  var r=await fetch('/api/system-theme/restore',{method:'POST'});
  if(r.ok){
    var j=await r.json();
    if(j.theme){
      volColor.value=j.theme.volume; alxPri.value=j.theme.alexa_primary; alxSec.value=j.theme.alexa_secondary;
      bootPri.value=j.theme.boot_primary; bootSec.value=j.theme.boot_secondary;
    }
    sysMsg.textContent='Stock animations restored!';
  }else{
    sysMsg.textContent='Restore failed: '+(await r.text());
  }
  refresh();
}
async function svc(service,action){
  await fetch('/api/service',{method:'POST',headers:{'Content-Type':'application/json'},
    body:JSON.stringify({service:service,action:action})});
  setTimeout(refresh,500);
}
function renderSavedPresets(list){
  savedPresets.innerHTML='';
  (list||[]).forEach(function(p){
    var wrap=document.createElement('div'); wrap.className='row'; wrap.style.flex='0 0 auto'; wrap.style.gap='2px';
    var b=document.createElement('button'); b.className='sm pri'; b.textContent=p.name;
    b.onclick=function(){
      palette=(p.colors||[]).slice(); render();
      if(p.bright){ bright.value=p.bright; bv.textContent=p.bright; }
      if(p.speed){ speed.value=p.speed; sv.textContent=p.speed; }
      setLed(p.mode==='per-led'?'exact':p.mode);
    };
    var del=document.createElement('button'); del.className='sm dng'; del.textContent='×';
    del.onclick=async function(){
      await fetch('/api/presets/delete',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({name:p.name})});
      refresh();
    };
    wrap.appendChild(b); wrap.appendChild(del);
    savedPresets.appendChild(wrap);
  });
}
async function saveUserPreset(){
  var name=prompt('Preset name:');
  if(!name||!name.trim()) return;
  var m=(curMode==='per-led')?'exact':(curMode==='alexa'||curMode==='off'?'gradient':curMode);
  await fetch('/api/presets/save',{method:'POST',headers:{'Content-Type':'application/json'},
    body:JSON.stringify({name:name.trim(),mode:m,colors:palette,bright:+bright.value,speed:+speed.value})});
  refresh();
}
async function refresh(){
  try{
    var d=await (await fetch('/api/status')).json();
    if(!hydrated){
      hydrated=true;
      if(Array.isArray(d.colors)&&d.colors.length>0){ palette=d.colors.slice(); render(); }
      if(d.bright){ bright.value=d.bright; bv.textContent=d.bright; }
      if(d.speed){ speed.value=d.speed; sv.textContent=d.speed; }
      if(typeof d.coexist==='boolean'){ coexistChk.checked=d.coexist; }
      if(d.system_theme){
        if(d.system_theme.volume) volColor.value=d.system_theme.volume;
        if(d.system_theme.alexa_primary) alxPri.value=d.system_theme.alexa_primary;
        if(d.system_theme.alexa_secondary) alxSec.value=d.system_theme.alexa_secondary;
        if(d.system_theme.boot_primary) bootPri.value=d.system_theme.boot_primary;
        if(d.system_theme.boot_secondary) bootSec.value=d.system_theme.boot_secondary;
      }
    }
    curMode=d.mode||'alexa';
    markActiveMode(d.mode);
    renderSavedPresets(d.presets);
    statusLine.textContent='LED mode: '+d.mode+' | Uptime: '+d.uptime_min+'m';
    stats.innerHTML=
      '<div class="pill">RAM free: '+d.mem_avail_mb+' / '+d.mem_total_mb+' MB</div>'+
      '<div class="pill">Light sensor: '+(d.lux||'n/a')+' lux</div>'+
      '<div class="pill">Alexa (puffin): '+(d.puffin||'n/a')+'</div>'+
      '<div class="pill">OTA daemon: '+(d.ace_otad||'n/a')+'</div>'+
      (d.host_stats&&d.host_stats.updated_at?'<div class="pill">Laptop: '+Math.round(d.host_stats.temp_c)+'°C | CPU '+Math.round(d.host_stats.cpu)+'% | RAM '+Math.round(d.host_stats.ram)+'%</div>':'');
  }catch(e){statusLine.textContent='Disconnected';}
}
render(); refresh(); setInterval(refresh,4000);
(function initRing(){
  var ns='http://www.w3.org/2000/svg';
  var glowEls=[], ledEls=[];
  function arcPath(r,a0,a1){
    var x0=110+r*Math.cos(a0), y0=110+r*Math.sin(a0);
    var x1=110+r*Math.cos(a1), y1=110+r*Math.sin(a1);
    return 'M '+x0.toFixed(2)+' '+y0.toFixed(2)+' A '+r+' '+r+' 0 0 1 '+x1.toFixed(2)+' '+y1.toFixed(2);
  }
  for(var i=0;i<12;i++){
    var mid=(-90+i*30)*Math.PI/180;
    var span=11*Math.PI/180;
    var d=arcPath(92,mid-span,mid+span);
    var g=document.createElementNS(ns,'path');
    g.setAttribute('d',d); g.setAttribute('fill','none'); g.setAttribute('stroke','#000000');
    g.setAttribute('stroke-width','11'); g.setAttribute('stroke-linecap','round');
    ringGlow.appendChild(g); glowEls.push(g);
    var l=document.createElementNS(ns,'path');
    l.setAttribute('d',d); l.setAttribute('fill','none'); l.setAttribute('stroke','#1a2035');
    l.setAttribute('stroke-width','5.5'); l.setAttribute('stroke-linecap','round');
    ringLeds.appendChild(l); ledEls.push(l);
  }
  function updateRing(cols){
    if(!Array.isArray(cols)) return;
    for(var i=0;i<12&&i<cols.length;i++){
      var c=cols[i]||'#000000';
      var off=(c==='#000000');
      glowEls[i].setAttribute('stroke', off?'transparent':c);
      ledEls[i].setAttribute('stroke', off?'#1a2035':c);
    }
  }
  var updateRingFn;
  window._setRingColors=function(cols){ if(updateRingFn) updateRingFn(cols); };
  function updateRing(cols){
    if(!Array.isArray(cols)) return;
    for(var i=0;i<12&&i<cols.length;i++){
      var c=cols[i]||'#000000';
      var off=(c==='#000000');
      glowEls[i].setAttribute('stroke', off?'transparent':c);
      ledEls[i].setAttribute('stroke', off?'#1a2035':c);
    }
  }
  updateRingFn=updateRing;
  var es=null;
  function connectStream(){
    if(es){ try{es.close();}catch(e){} }
    es=new EventSource('/api/led/stream');
    es.onmessage=function(ev){ if(!window._browserPreviewActive){ try{updateRing(JSON.parse(ev.data));}catch(e){} } };
    es.onerror=function(){
      if(es&&es.readyState===EventSource.CLOSED){ setTimeout(connectStream,2000); }
    };
  }
  connectStream();
})();

var allAnims=[], selAnim=null, selOrigRaw='', previewTimer=null;
window._browserPreviewActive=false;
async function loadAnimList(){
  try{
    var d=await (await fetch('/api/animations')).json();
    allAnims=d.animations||[];
    animCount.textContent=allAnims.length;
    renderAnimList();
  }catch(e){}
}
function renderAnimList(){
  var q=(animSearch.value||'').toLowerCase();
  animList.innerHTML='';
  allAnims.filter(function(a){ return a.name.toLowerCase().indexOf(q)>=0; }).forEach(function(a){
    var d=document.createElement('div');
    d.className='anim-item'+(selAnim===a.name?' sel':'');
    d.innerHTML='<span>'+a.name+'</span>'+(a.modified?'<span class="badge">modified</span>':'');
    d.onclick=function(){ selectAnim(a.name); };
    animList.appendChild(d);
  });
}
function parseAnimJS(raw){
  var lines=raw.replace(/\r\n/g,'\n').split('\n'), loopIdx=-1, frames=[];
  for(var i=0;i<lines.length;i++){
    var t=lines[i].trim();
    if(!t||t[0]==='#') continue;
    if(t==='loop'){ if(loopIdx<0) loopIdx=frames.length; continue; }
    var col=t.indexOf(':');
    if(col<0) return {err:'Line '+(i+1)+': missing :'};
    var dur=parseInt(t.slice(0,col),10);
    if(isNaN(dur)||dur<0) return {err:'Line '+(i+1)+': bad duration'};
    var parts=t.slice(col+1).split(',');
    if(parts.length!==12) return {err:'Line '+(i+1)+': need 12 LEDs, got '+parts.length};
    var leds=[];
    for(var j=0;j<12;j++){
      var tok=parts[j].trim();
      if(/^[0-9a-fA-F]{3}$/.test(tok)){
        leds.push('#'+tok[0]+tok[0]+tok[1]+tok[1]+tok[2]+tok[2]);
      }else if(/^[0-9a-fA-F]{6}$/.test(tok)){
        leds.push('#'+tok);
      }else{
        return {err:'Line '+(i+1)+': bad LED "'+tok+'"'};
      }
    }
    frames.push({durationMs:dur,leds:leds});
  }
  if(!frames.length) return {err:'No frames found'};
  return {loopIndex:loopIdx,frames:frames};
}
function startBrowserPreview(parsed, label){
  stopBrowserPreview(true);
  if(!parsed||!parsed.frames||!parsed.frames.length) return;
  window._browserPreviewActive=true;
  previewBar.style.display='flex';
  previewLabel.textContent='Browser Preview: '+(label||selAnim||'');
  var idx=0;
  function step(){
    if(!window._browserPreviewActive) return;
    if(idx>=parsed.frames.length){
      if(parsed.loopIndex>=0 && parsed.loopIndex<parsed.frames.length) idx=parsed.loopIndex;
      else return;
    }
    var fr=parsed.frames[idx++];
    if(window._setRingColors) window._setRingColors(fr.leds);
    previewTimer=setTimeout(step, Math.max(15, fr.durationMs||50));
  }
  step();
}
function stopBrowserPreview(keepBar){
  window._browserPreviewActive=false;
  if(previewTimer){ clearTimeout(previewTimer); previewTimer=null; }
  if(!keepBar) previewBar.style.display='none';
}
async function selectAnim(name){
  selAnim=name; renderAnimList();
  animEditor.style.display='block';
  animSelName.textContent=name;
  animMsg.textContent='Loading...';
  var d=await (await fetch('/api/animations/'+encodeURIComponent(name))).json();
  selOrigRaw=d.orig_raw||d.raw||'';
  animRaw.value=d.raw||'';
  qrSpd.value=1; qrSpdLbl.textContent='1x';
  animMsg.textContent=d.modified?'Customized':'Stock';
  onRawInput();
}
function onRawInput(){
  var p=parseAnimJS(animRaw.value);
  if(p.err){ animValMsg.textContent='Invalid: '+p.err; return null; }
  animValMsg.textContent='Valid ('+p.frames.length+' frames)';
  startBrowserPreview(p, selAnim);
  return p;
}
function hexToRgb(h){ h=h.replace('#',''); return [parseInt(h.slice(0,2),16),parseInt(h.slice(2,4),16),parseInt(h.slice(4,6),16)]; }
function applyQuickRecolor(){
  if(!selOrigRaw) return;
  var pri=hexToRgb(qrPri.value), sec=hexToRgb(qrSec.value), spd=parseFloat(qrSpd.value)||1;
  var out=selOrigRaw.replace(/\r\n/g,'\n').split('\n').map(function(line){
    var t=line.trim();
    if(!t||t==='loop'||t[0]==='#') return line;
    var c=line.indexOf(':'); if(c<0) return line;
    var dur=Math.max(10, Math.round(parseInt(line.slice(0,c),10)/spd));
    var leds=line.slice(c+1).split(',').map(function(tok){
      var k=tok.trim();
      if(k==='000'||k==='000000') return k;
      var r,g,b,is6=(k.length===6);
      if(k.length===3){ r=parseInt(k[0],16)*17; g=parseInt(k[1],16)*17; b=parseInt(k[2],16)*17; }
      else if(is6){ r=parseInt(k.slice(0,2),16); g=parseInt(k.slice(2,4),16); b=parseInt(k.slice(4,6),16); }
      else return tok;
      var isSec=(r>=32&&g>=128)||(g>=192)||(g>b)||(r>b);
      var tgt=isSec?sec:pri;
      var lum=Math.max(r,g,b)/255;
      if(is6){
        var nr=Math.min(255,Math.round(tgt[0]*lum)), ng=Math.min(255,Math.round(tgt[1]*lum)), nb=Math.min(255,Math.round(tgt[2]*lum));
        return [nr,ng,nb].map(function(v){return v.toString(16).padStart(2,'0').toUpperCase();}).join('');
      }else{
        var nr=Math.min(15,Math.round(tgt[0]/255*15*lum)), ng=Math.min(15,Math.round(tgt[1]/255*15*lum)), nb=Math.min(15,Math.round(tgt[2]/255*15*lum));
        return nr.toString(16).toUpperCase()+ng.toString(16).toUpperCase()+nb.toString(16).toUpperCase();
      }
    });
    return dur+':'+leds.join(',');
  }).join('\n');
  animRaw.value=out;
  onRawInput();
}
async function previewSavedAnim(){
  if(!selAnim) return;
  await fetch('/api/animations/'+encodeURIComponent(selAnim)+'/preview',{method:'POST'});
  animMsg.textContent='Playing saved '+selAnim+' on Dot';
}
async function previewRawAnim(){
  var p=onRawInput(); if(!p) return;
  var r=await fetch('/api/animations/preview-raw',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({raw:animRaw.value})});
  animMsg.textContent=r.ok?'Playing unsaved edit on Dot':'Error: '+(await r.text());
}
async function stopAllPreview(){
  stopBrowserPreview();
  await fetch('/api/system-theme/preview',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({pattern:'clear'})});
  animMsg.textContent='Preview stopped';
}
async function saveAnim(){
  if(!selAnim) return;
  var p=onRawInput(); if(!p){ animMsg.textContent='Fix validation errors first'; return; }
  animMsg.textContent='Saving to /system/etc/led-resources/...';
  var r=await fetch('/api/animations/'+encodeURIComponent(selAnim)+'/save',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({raw:animRaw.value})});
  animMsg.textContent=r.ok?'Saved & restarted ledcontroller!':'Error: '+(await r.text());
  loadAnimList();
}
async function restoreAnim(){
  if(!selAnim || !confirm('Restore stock '+selAnim+'?')) return;
  var r=await fetch('/api/animations/'+encodeURIComponent(selAnim)+'/restore',{method:'POST'});
  if(r.ok){
    var j=await r.json();
    animRaw.value=j.raw||'';
    onRawInput();
    animMsg.textContent='Restored stock '+selAnim;
    loadAnimList();
  }else{
    animMsg.textContent='Restore failed: '+(await r.text());
  }
}
loadAnimList();
</script></body></html>`
