#!/usr/bin/env python3
import math
import socket
import struct
import subprocess
import sys

HOST = sys.argv[1] if len(sys.argv) > 1 else "192.168.0.198"
PORT = int(sys.argv[2]) if len(sys.argv) > 2 else 8081

RATE = 22050
CHUNK_SAMPLES = 735  # ~33ms (30 FPS)
CHUNK_BYTES = CHUNK_SAMPLES * 2

# 6 target frequencies (Hz) for symmetrical 12-LED ring (bass -> treble)
FREQS = [65, 140, 300, 700, 1600, 3600]
N_DFT = 256
COEFFS = [2.0 * math.cos(2.0 * math.pi * f / RATE) for f in FREQS]

sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
proc = subprocess.Popen(
    [
        "parec",
        "--format=s16le",
        "--channels=1",
        f"--rate={RATE}",
        "--latency-msec=20",
        "-d",
        "@DEFAULT_MONITOR@",
    ],
    stdout=subprocess.PIPE,
    stderr=subprocess.DEVNULL,
)

smooth = [0.0] * 6
agc_peak = 0.08

try:
    while True:
        raw = proc.stdout.read(CHUNK_BYTES)
        if not raw or len(raw) < CHUNK_BYTES:
            break
        samples = struct.unpack(f"<{CHUNK_SAMPLES}h", raw)
        # Normalize -1..1 on last N_DFT samples for Goertzel
        win = [s / 32768.0 for s in samples[-N_DFT:]]
        rms = math.sqrt(sum(x * x for x in win) / N_DFT)

        bands = []
        for idx, coeff in enumerate(COEFFS):
            q1 = 0.0
            q2 = 0.0
            for x in win:
                q0 = coeff * q1 - q2 + x
                q2 = q1
                q1 = q0
            mag = math.sqrt(max(0.0, q1 * q1 + q2 * q2 - q1 * q2 * coeff)) / (N_DFT * 0.5)
            # Blend with overall RMS so quiet bass/beats still feel responsive
            val = mag * 0.75 + rms * 0.45
            bands.append(val)

        cur_max = max(bands) if bands else 0.0
        if cur_max > agc_peak:
            agc_peak = agc_peak * 0.6 + cur_max * 0.4
        else:
            agc_peak = max(0.04, agc_peak * 0.992)

        for i in range(6):
            norm = min(1.0, (bands[i] / agc_peak) ** 1.15)
            if norm > smooth[i]:
                smooth[i] = smooth[i] * 0.25 + norm * 0.75
            else:
                smooth[i] = smooth[i] * 0.76 + norm * 0.24

        # Mirror 6 bands symmetrically: Right (0..5) and Left (11..6)
        leds = [0] * 12
        for i in range(6):
            b = max(10, min(255, int(smooth[i] * 255)))
            leds[i] = b
            leds[11 - i] = b
        sock.sendto(bytes(leds), (HOST, PORT))
finally:
    proc.terminate()
    proc.wait()
