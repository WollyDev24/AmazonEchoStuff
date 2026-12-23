#!/usr/bin/env python3
import json
import math
import sys
import urllib.parse
import urllib.request
from PySide6.QtCore import Qt, QPointF, QRectF, QThread, QTimer, Signal
from PySide6.QtGui import (
    QColor,
    QFont,
    QLinearGradient,
    QPainter,
    QPen,
    QPixmap,
    QRadialGradient,
)
from PySide6.QtWidgets import (
    QApplication,
    QCheckBox,
    QColorDialog,
    QFrame,
    QGridLayout,
    QHBoxLayout,
    QInputDialog,
    QLabel,
    QLineEdit,
    QListWidget,
    QListWidgetItem,
    QMainWindow,
    QMessageBox,
    QPlainTextEdit,
    QPushButton,
    QScrollArea,
    QSlider,
    QStackedWidget,
    QVBoxLayout,
    QWidget,
)

DEFAULT_HOST = "http://192.168.0.198:8080"


class StreamThread(QThread):
    frame_received = Signal(list)
    disconnected = Signal()

    def __init__(self, base_url: str):
        super().__init__()
        self.base_url = base_url
        self._running = True

    def stop(self):
        self._running = False

    def run(self):
        while self._running:
            try:
                req = urllib.request.Request(f"{self.base_url}/api/led/stream")
                with urllib.request.urlopen(req, timeout=15) as resp:
                    for raw_line in resp:
                        if not self._running:
                            return
                        line = raw_line.decode("utf-8", errors="ignore").strip()
                        if line.startswith("data: "):
                            try:
                                cols = json.loads(line[6:])
                                if isinstance(cols, list) and len(cols) >= 12:
                                    self.frame_received.emit(cols[:12])
                            except Exception:
                                pass
            except Exception:
                self.disconnected.emit()
                self.msleep(2000)


class ApiWorker(QThread):
    finished_ok = Signal(str, object)
    finished_err = Signal(str, str)

    def __init__(self, tag: str, url: str, method: str = "GET", payload=None):
        super().__init__()
        self.tag = tag
        self.url = url
        self.method = method
        self.payload = payload

    def run(self):
        try:
            data = None
            headers = {}
            if self.payload is not None:
                data = json.dumps(self.payload).encode("utf-8")
                headers["Content-Type"] = "application/json"
            req = urllib.request.Request(self.url, data=data, headers=headers, method=self.method)
            with urllib.request.urlopen(req, timeout=12) as resp:
                body = resp.read().decode("utf-8", errors="ignore")
                try:
                    parsed = json.loads(body) if body else {}
                except Exception:
                    parsed = body
                self.finished_ok.emit(self.tag, parsed)
        except Exception as e:
            self.finished_err.emit(self.tag, str(e))


class EchoStageWidget(QWidget):
    """OpenLogi-style light device stage with Echo Dot graphic, live 12-LED ring, and callout cards."""

    button_clicked = Signal(str)

    def __init__(self, parent=None):
        super().__init__(parent)
        self.leds = ["#000000"] * 12
        self.cur_mode = "aurora"
        self.setMinimumSize(420, 480)

    def set_leds(self, cols: list[str]):
        self.leds = list(cols[:12]) + ["#000000"] * max(0, 12 - len(cols))
        self.update()

    def set_mode(self, mode: str):
        self.cur_mode = mode
        self.update()

    def _draw_callout(self, p: QPainter, target: QPointF, elbow: QPointF, box_rect: QRectF, title: str, subtitle: str):
        p.setPen(QPen(QColor("#CBD5E1"), 1.2, Qt.DashLine))
        p.drawLine(target, elbow)
        edge_x = box_rect.right() if box_rect.center().x() < elbow.x() else box_rect.left()
        p.drawLine(elbow, QPointF(edge_x, box_rect.center().y()))

        # Target dot
        p.setPen(Qt.NoPen)
        p.setBrush(QColor("#111827"))
        p.drawEllipse(target, 3.2, 3.2)

        # Floating white card
        p.setPen(QPen(QColor("#E2E8F0"), 1.0))
        p.setBrush(QColor("#FFFFFF"))
        p.drawRoundedRect(box_rect, 10, 10)

        p.setPen(QColor("#64748B"))
        p.setFont(QFont("sans-serif", 8))
        p.drawText(box_rect.adjusted(12, 8, -12, -22), Qt.AlignLeft | Qt.AlignVCenter, title)

        p.setPen(QColor("#0F172A"))
        p.setFont(QFont("sans-serif", 9, QFont.DemiBold))
        p.drawText(box_rect.adjusted(12, 24, -12, -6), Qt.AlignLeft | Qt.AlignVCenter, subtitle)

    def paintEvent(self, event):
        p = QPainter(self)
        p.setRenderHint(QPainter.Antialiasing)

        w, h = self.width(), self.height()
        # Subtle stage header text
        p.setPen(QColor("#64748B"))
        p.setFont(QFont("sans-serif", 9))
        p.drawText(20, 26, "Live hardware ring & physical button bindings.")
        p.drawText(w - 150, 26, f"Active: {self.cur_mode}")

        cx, cy = w * 0.54, h * 0.52
        r_outer = min(w * 0.30, h * 0.32)

        # Soft ground shadow
        shadow = QRadialGradient(cx, cy + 8, r_outer * 1.15)
        shadow.setColorAt(0.70, QColor(15, 23, 42, 55))
        shadow.setColorAt(1.0, QColor(15, 23, 42, 0))
        p.setPen(Qt.NoPen)
        p.setBrush(shadow)
        p.drawEllipse(QRectF(cx - r_outer * 1.15, cy - r_outer * 1.05, r_outer * 2.3, r_outer * 2.25))

        # Echo Dot body
        body_grad = QRadialGradient(cx - r_outer * 0.25, cy - r_outer * 0.25, r_outer * 1.25)
        body_grad.setColorAt(0.0, QColor("#333B4F"))
        body_grad.setColorAt(0.65, QColor("#181D29"))
        body_grad.setColorAt(1.0, QColor("#0B0E16"))
        p.setBrush(body_grad)
        p.setPen(QPen(QColor("#0F172A"), 1.5))
        p.drawEllipse(QRectF(cx - r_outer, cy - r_outer, r_outer * 2, r_outer * 2))

        # Inner matte plate
        r_inner = r_outer * 0.81
        top_grad = QRadialGradient(cx, cy - r_inner * 0.15, r_inner * 1.1)
        top_grad.setColorAt(0.0, QColor("#242A3A"))
        top_grad.setColorAt(1.0, QColor("#131722"))
        p.setBrush(top_grad)
        p.setPen(QPen(QColor(255, 255, 255, 22), 1.0))
        p.drawEllipse(QRectF(cx - r_inner, cy - r_inner, r_inner * 2, r_inner * 2))

        # 12 LED ring segments
        r_ring = r_outer * 0.90
        ring_rect = QRectF(cx - r_ring, cy - r_ring, r_ring * 2, r_ring * 2)
        for i in range(12):
            c_hex = self.leds[i] if i < len(self.leds) else "#000000"
            is_off = (c_hex.lower() == "#000000")
            col = QColor("#262D40") if is_off else QColor(c_hex)
            start_deg = 90.0 - i * 30.0 - 11.0
            span_deg = 22.0

            if not is_off:
                glow = QColor(col)
                glow.setAlpha(95)
                p.setPen(QPen(glow, max(10.0, r_outer * 0.12), Qt.SolidLine, Qt.RoundCap))
                p.drawArc(ring_rect, int(start_deg * 16), int(span_deg * 16))

            p.setPen(QPen(col, max(4.5, r_outer * 0.055), Qt.SolidLine, Qt.RoundCap))
            p.drawArc(ring_rect, int(start_deg * 16), int(span_deg * 16))

        # 4 physical buttons
        btn_r = r_inner * 0.56
        p.setPen(QPen(QColor(255, 255, 255, 110), 1.7, Qt.SolidLine, Qt.RoundCap))
        p.setBrush(Qt.NoBrush)
        # Action (top)
        p.drawEllipse(QRectF(cx - 4.5, cy - btn_r - 4.5, 9, 9))
        # Mute (bottom)
        p.drawEllipse(QRectF(cx - 5.5, cy + btn_r - 5.5, 11, 11))
        p.drawLine(int(cx - 3.5), int(cy + btn_r + 3.5), int(cx + 3.5), int(cy + btn_r - 3.5))
        # Vol - (left)
        p.drawLine(int(cx - btn_r - 4.5), int(cy), int(cx - btn_r + 4.5), int(cy))
        # Vol + (right)
        p.drawLine(int(cx + btn_r - 4.5), int(cy), int(cx + btn_r + 4.5), int(cy))
        p.drawLine(int(cx + btn_r), int(cy - 4.5), int(cx + btn_r), int(cy + 4.5))

        # Mic pinholes
        p.setPen(Qt.NoPen)
        p.setBrush(QColor(255, 255, 255, 36))
        for k in range(7):
            ang = k * (2 * math.pi / 7.0)
            p.drawEllipse(QRectF(cx + math.cos(ang) * r_inner * 0.85 - 1.5, cy + math.sin(ang) * r_inner * 0.85 - 1.5, 3, 3))

        # OpenLogi-style callout cards
        box_w = min(172.0, max(148.0, cx - r_outer - 18.0))
        if w > 380:
            self._draw_callout(
                p,
                QPointF(cx, cy - btn_r),
                QPointF(cx - r_outer * 0.85, cy - btn_r - 24),
                QRectF(16, cy - btn_r - 48, box_w, 48),
                "Alexa Action",
                "2x Music • Hold Monitor",
            )
            self._draw_callout(
                p,
                QPointF(cx, cy + btn_r),
                QPointF(cx - r_outer * 0.85, cy + btn_r + 22),
                QRectF(16, cy + btn_r - 2, box_w, 48),
                "Mute Button",
                "Prev in Music Mode",
            )
            self._draw_callout(
                p,
                QPointF(cx - btn_r, cy),
                QPointF(cx - r_outer * 0.85, cy),
                QRectF(16, cy - 24, box_w, 48),
                "Volume -",
                "2x Live Visualizer",
            )


class MiniRingWidget(QWidget):
    """44x44 live animated 12-LED preview ring for each effect card."""

    def __init__(self, mode: str, colors: list[str], parent=None):
        super().__init__(parent)
        self.mode = mode
        self.rgb = [self._hex_to_rgb(c) for c in (colors or ["#00e5ff", "#ff00aa"])]
        self.phase = 0.0
        self.setFixedSize(46, 46)

    @staticmethod
    def _hex_to_rgb(h: str) -> tuple[int, int, int]:
        h = h.lstrip("#")
        if len(h) != 6:
            return (0, 229, 255)
        return (int(h[0:2], 16), int(h[2:4], 16), int(h[4:6], 16))

    def step(self, dt: float = 0.028):
        self.phase = (self.phase + dt) % 1.0
        self.update()

    def _led_color(self, i: int) -> QColor:
        c = self.rgb
        n = len(c)
        p = self.phase
        m = self.mode

        def mix(c1, c2, t):
            return (
                int(c1[0] * (1 - t) + c2[0] * t),
                int(c1[1] * (1 - t) + c2[1] * t),
                int(c1[2] * (1 - t) + c2[2] * t),
            )

        def grad_at(pos):
            sc = (pos % 1.0) * n
            idx = int(sc) % n
            return mix(c[idx], c[(idx + 1) % n], sc - math.floor(sc))

        if m in ("spin", "rainbow"):
            rc = [(255,0,0),(255,255,0),(0,255,0),(0,255,255),(0,0,255),(255,0,255)] if m == "rainbow" else c
            sc = ((i / 12.0 - p) % 1.0) * len(rc)
            idx = int(sc) % len(rc)
            r, g, b = mix(rc[idx], rc[(idx + 1) % len(rc)], sc - math.floor(sc))
            return QColor(r, g, b)
        if m == "comet":
            head = p * 12.0
            ahead = (i - head) % 12.0
            lvl = (1 - ahead) ** 1.5 if ahead < 1.0 else ((1 - (12.0 - ahead) / 5.5) ** 2.5 if 12.0 - ahead < 5.5 else 0.05)
            col = c[i % n]
            return QColor(int(col[0] * lvl), int(col[1] * lvl), int(col[2] * lvl))
        if m == "meteor":
            h1 = p * 12.0
            h2 = (12.0 - h1 + 6.0) % 12.0
            a1, a2 = (i - h1) % 12.0, (h2 - i) % 12.0
            l1 = (1 - a1) ** 1.5 if a1 < 1.0 else ((1 - (12.0 - a1) / 4.5) ** 2.5 if 12.0 - a1 < 4.5 else 0.0)
            l2 = (1 - a2) ** 1.5 if a2 < 1.0 else ((1 - (12.0 - a2) / 4.5) ** 2.5 if 12.0 - a2 < 4.5 else 0.0)
            c1, c2 = c[0], c[-1]
            return QColor(min(255, int(c1[0]*l1+c2[0]*l2)), min(255, int(c1[1]*l1+c2[1]*l2)), min(255, int(c1[2]*l1+c2[2]*l2)))
        if m == "ripple":
            rad = p * 11.0 - 2.0
            d = float(i if i <= 6 else 12 - i)
            diff = abs(d - rad)
            lvl = (math.cos(diff / 3.0 * math.pi / 2.0) ** 2) if diff < 3.0 else 0.05
            col = c[i % n]
            return QColor(int(col[0] * lvl), int(col[1] * lvl), int(col[2] * lvl))
        if m == "kitt":
            t = p * 2.0
            if t > 1.0: t = 2.0 - t
            dist = abs(t * 11.0 - i)
            lvl = (1.0 - dist / 3.2) ** 2.4 if dist < 3.2 else 0.05
            col = c[0]
            return QColor(int(col[0] * lvl), int(col[1] * lvl), int(col[2] * lvl))
        if m in ("aurora", "plasma", "lava", "mirror"):
            t = p * 2.0 * math.pi
            a = (i if m != "mirror" else (i if i <= 6 else 12 - i)) * math.pi / 6.0
            v = (math.sin(a - t) + math.cos(2 * a + t) + 2.0) / 4.0
            r, g, b = grad_at(v)
            return QColor(r, g, b)
        if m in ("breathe", "pulse", "twinkle"):
            ph = p * 2.0 * math.pi + (i * 1.7 if m == "twinkle" else 0.0)
            lvl = 0.12 + 0.88 * ((math.sin(ph) + 1.0) / 2.0) ** 2.0
            col = c[i % n]
            return QColor(int(col[0] * lvl), int(col[1] * lvl), int(col[2] * lvl))
        if m in ("fire", "candle"):
            v = 0.45 + 0.55 * ((math.sin(p * 6 * math.pi + i * 2.1) + 1.0) / 2.0)
            return QColor(int(255 * v), int(105 * v * v), int(15 * v * v))
        if m == "police":
            half = int(p * 4) % 2
            if (half == 0 and i < 6) or (half == 1 and i >= 6):
                return QColor(255, 20, 20) if half == 0 else QColor(20, 90, 255)
            return QColor(20, 25, 40)
        if m == "storm":
            fl = ((math.sin(p * 8 * math.pi + i * 0.9) + 1.0) / 2.0) ** 6.0
            return QColor(int(18 + 230 * fl), int(24 + 225 * fl), int(70 + 185 * fl))
        if m == "matrix":
            lvl = 0.08
            for k in range(3):
                h = (p * 12.0 + k * 4.0) % 12.0
                ah = (i - h) % 12.0
                v = (1 - ah / 0.9) ** 1.5 if ah < 0.9 else ((1 - (12 - ah) / 3.5) ** 2.4 if 12 - ah < 3.5 else 0.0)
                lvl = max(lvl, v)
            return QColor(int(20 * lvl * lvl), int(255 * lvl), int(70 * lvl))
        if m == "chase":
            v = ((1.0 + math.cos((i - p * 12.0) * 2.0 * math.pi / 4.0)) / 2.0) ** 2
            col = c[i % n]
            return QColor(int(col[0] * v), int(col[1] * v), int(col[2] * v))
        if m == "wipe":
            t = max(0.0, min(1.0, p * 12.0 - i))
            r, g, b = mix(c[0], c[-1], t)
            return QColor(r, g, b)
        if m == "bouncing":
            u = p * 2.0
            if u > 1.0: u = 2.0 - u
            pos = 6.0 * (1.0 - (1.0 - u) ** 2)
            d = float(i if i <= 6 else 12 - i)
            dist = abs(d - pos)
            lvl = (1.0 - dist / 2.2) ** 2.2 if dist < 2.2 else 0.05
            col = c[i % n]
            return QColor(int(col[0] * lvl), int(col[1] * lvl), int(col[2] * lvl))
        if m == "radar":
            head = p * 12.0
            ah = (i - head) % 12.0
            lvl = (1 - ah / 0.8) ** 1.5 if ah < 0.8 else (max(0.04, (1 - (12 - ah) / 6.5) ** 2.2) if 12 - ah < 6.5 else 0.04)
            col = c[0]
            return QColor(int(col[0] * lvl), int(col[1] * lvl), int(col[2] * lvl))
        if m == "dna":
            t = p * 2.0 * math.pi
            a = i * math.pi / 6.0
            s1 = ((math.sin(a * 2.0 - t) + 1.0) / 2.0) ** 2.0
            s2 = ((math.sin(a * 2.0 - t + math.pi) + 1.0) / 2.0) ** 2.0
            return QColor(min(255, int(c[0][0]*s1+c[-1][0]*s2)), min(255, int(c[0][1]*s1+c[-1][1]*s2)), min(255, int(c[0][2]*s1+c[-1][2]*s2)))
        if m == "waterfall":
            d = float(i if i <= 6 else 12 - i)
            w1 = ((math.sin(d * 1.1 - p * 12.0) + 1.0) / 2.0) ** 2.0
            lvl = 0.15 + 0.85 * w1
            col = c[i % n]
            return QColor(int(col[0] * lvl), int(col[1] * lvl), int(col[2] * lvl))
        if m == "prism":
            t = p * 2.0 * math.pi
            a = i * math.pi / 6.0
            return QColor(int(255*((math.sin(a+t)+1)/2)**1.8), int(255*((math.sin(a+t*2+2.1)+1)/2)**1.8), int(255*((math.sin(a-t+4.2)+1)/2)**1.8))
        # sparkle / confetti
        v = ((math.sin(p * 4 * math.pi + i * 2.7) + 1.0) / 2.0) ** 3.0
        col = c[i % n]
        return QColor(int(col[0] * max(0.1, v)), int(col[1] * max(0.1, v)), int(col[2] * max(0.1, v)))

    def paintEvent(self, event):
        p = QPainter(self)
        p.setRenderHint(QPainter.Antialiasing)
        cx, cy = self.width() / 2.0, self.height() / 2.0
        p.setPen(Qt.NoPen)
        p.setBrush(QColor("#0F172A"))
        p.drawEllipse(QRectF(2, 2, self.width() - 4, self.height() - 4))
        rect = QRectF(7, 7, self.width() - 14, self.height() - 14)
        for i in range(12):
            col = self._led_color(i)
            p.setPen(QPen(col, 3.2, Qt.SolidLine, Qt.RoundCap))
            p.drawArc(rect, int((90.0 - i * 30.0 - 9.0) * 16), int(18.0 * 16))


class GradientBar(QWidget):
    def __init__(self):
        super().__init__()
        self.colors = ["#ff00aa", "#00e5ff", "#7b2cbf"]
        self.setFixedHeight(14)

    def set_colors(self, cols: list[str]):
        self.colors = cols or ["#000000"]
        self.update()

    def paintEvent(self, event):
        p = QPainter(self)
        p.setRenderHint(QPainter.Antialiasing)
        grad = QLinearGradient(0, 0, self.width(), 0)
        if len(self.colors) == 1:
            grad.setColorAt(0.0, QColor(self.colors[0]))
            grad.setColorAt(1.0, QColor(self.colors[0]))
        else:
            for i, c in enumerate(self.colors):
                grad.setColorAt(i / (len(self.colors) - 1), QColor(c))
        p.setPen(QPen(QColor("#E2E8F0"), 1))
        p.setBrush(grad)
        p.drawRoundedRect(QRectF(0.5, 0.5, self.width() - 1, self.height() - 1), 6, 6)


class EchoControlWindow(QMainWindow):
    def __init__(self):
        super().__init__()
        self.setWindowTitle("OpenEcho — Echo Dot 2nd Gen")
        self.resize(1160, 720)
        self.base_url = DEFAULT_HOST
        self.palette = ["#ff00aa", "#00e5ff", "#7b2cbf"]
        self.cur_mode = "alexa"
        self.hydrated = False
        self.workers: list[ApiWorker] = []
        self.all_anims: list[dict] = []
        self.sel_anim: str | None = None
        self._last_presets = None

        self.sys_colors = {
            "volume": "#ffffff",
            "alexa_primary": "#0099ff",
            "alexa_secondary": "#2299ff",
            "boot_primary": "#0033ff",
            "boot_secondary": "#00ffff",
        }

        self._bright_timer = QTimer(self)
        self._bright_timer.setSingleShot(True)
        self._bright_timer.timeout.connect(self._send_bright)

        self._speed_timer = QTimer(self)
        self._speed_timer.setSingleShot(True)
        self._speed_timer.timeout.connect(self._send_speed)

        self._build_ui()
        self._apply_openlogi_theme()
        self._start_stream()

        self._poll_timer = QTimer(self)
        self._poll_timer.timeout.connect(self.refresh_status)
        self._poll_timer.start(3500)
        self.refresh_status()
        self.load_animations()

    def _build_ui(self):
        root = QWidget()
        self.setCentralWidget(root)
        outer = QVBoxLayout(root)
        outer.setContentsMargins(0, 0, 0, 0)
        outer.setSpacing(0)

        # TOP BAR (OpenLogi style)
        topbar = QFrame()
        topbar.setObjectName("TopBar")
        topbar.setFixedHeight(54)
        tb_lay = QHBoxLayout(topbar)
        tb_lay.setContentsMargins(18, 0, 18, 0)
        tb_lay.setSpacing(8)

        dev_lbl = QLabel("Echo Dot 2nd Gen")
        dev_lbl.setFont(QFont("sans-serif", 13, QFont.Bold))
        tb_lay.addWidget(dev_lbl)
        tb_lay.addStretch()

        self.laptop_pill = QLabel("Laptop: --")
        self.laptop_pill.setObjectName("HeaderPill")
        self.laptop_pill.setFixedHeight(26)
        tb_lay.addWidget(self.laptop_pill, alignment=Qt.AlignVCenter)

        self.conn_pill = QLabel("●  Connected")
        self.conn_pill.setObjectName("ConnPill")
        self.conn_pill.setFixedHeight(26)
        tb_lay.addWidget(self.conn_pill, alignment=Qt.AlignVCenter)
        outer.addWidget(topbar)

        # 3-PANE BODY: Left Nav | Echo Stage (left of inspector) | Right Inspector
        body = QHBoxLayout()
        body.setContentsMargins(0, 0, 0, 0)
        body.setSpacing(0)
        outer.addLayout(body, 1)

        # 1. Left Navigation Rail
        nav = QFrame()
        nav.setObjectName("Sidebar")
        nav.setFixedWidth(175)
        nav_lay = QVBoxLayout(nav)
        nav_lay.setContentsMargins(12, 16, 12, 16)
        nav_lay.setSpacing(6)

        self.nav_btns: list[QPushButton] = []
        for idx, label in enumerate(["LED Ring", "Effects", "Buttons", "System Colors", "Animations", "Wi-Fi", "Device"]):
            b = QPushButton(label)
            b.setObjectName("NavBtn")
            b.setCheckable(True)
            b.clicked.connect(lambda _=False, i=idx: self._switch_page(i))
            nav_lay.addWidget(b)
            self.nav_btns.append(b)
        nav_lay.addStretch()
        body.addWidget(nav)

        # 2. Center-Left Echo Dot Stage
        stage_wrap = QFrame()
        stage_wrap.setObjectName("Stage")
        st_lay = QVBoxLayout(stage_wrap)
        st_lay.setContentsMargins(0, 0, 0, 0)
        self.stage = EchoStageWidget()
        st_lay.addWidget(self.stage)
        body.addWidget(stage_wrap, 1)

        # 3. Right Inspector Panel
        insp = QFrame()
        insp.setObjectName("Inspector")
        insp.setMinimumWidth(430)
        insp.setMaximumWidth(480)
        insp_lay = QVBoxLayout(insp)
        insp_lay.setContentsMargins(0, 0, 0, 0)

        self.stack = QStackedWidget()
        insp_lay.addWidget(self.stack)
        body.addWidget(insp)

        self._build_led_page()
        self._build_effects_page()
        self._build_buttons_page()
        self._build_syscolors_page()
        self._build_anims_page()
        self._build_wifi_page()
        self._build_device_page()

        self._effects_timer = QTimer(self)
        self._effects_timer.timeout.connect(self._tick_mini_rings)

        self._switch_page(0)
        self.load_device_info()

    def _switch_page(self, idx: int):
        self.stack.setCurrentIndex(idx)
        for i, b in enumerate(self.nav_btns):
            b.setChecked(i == idx)
        if hasattr(self, "_effects_timer"):
            if idx == 1:
                self._effects_timer.start(50)
            else:
                self._effects_timer.stop()

    def _tick_mini_rings(self):
        for mr in getattr(self, "mini_rings", []):
            mr.step()

    def _wrap_scroll(self, widget: QWidget) -> QScrollArea:
        sa = QScrollArea()
        sa.setWidgetResizable(True)
        sa.setFrameShape(QFrame.NoFrame)
        sa.setWidget(widget)
        return sa

    def _build_led_page(self):
        page = QWidget()
        lay = QVBoxLayout(page)
        lay.setContentsMargins(16, 10, 16, 10)
        lay.setSpacing(5)

        hdr = QLabel("LED Ring Inspector")
        hdr.setFont(QFont("sans-serif", 12, QFont.Bold))
        lay.addWidget(hdr)

        self.grad_bar = GradientBar()
        lay.addWidget(self.grad_bar)

        self.swatch_row = QHBoxLayout()
        self.swatch_row.setSpacing(5)
        lay.addLayout(self.swatch_row)

        pal_btns = QHBoxLayout()
        pal_btns.setSpacing(5)
        add_b = QPushButton("+ Add")
        add_b.clicked.connect(self._add_color)
        rem_b = QPushButton("- Del")
        rem_b.clicked.connect(self._remove_color)
        pal_btns.addWidget(add_b)
        pal_btns.addWidget(rem_b)
        for name, cols in [
            ("Pastel", ["#5bcefa", "#f5a9b8", "#ffffff", "#f5a9b8"]),
            ("Cyber", ["#ff0080", "#7928ca", "#00e5ff"]),
            ("Sunset", ["#ff6a00", "#ee0979", "#7b2cbf"]),
        ]:
            pb = QPushButton(name)
            pb.clicked.connect(lambda _=False, c=cols: self._set_palette(c))
            pal_btns.addWidget(pb)
        lay.addLayout(pal_btns)

        self.bright_lbl = QLabel("Brightness: 80%")
        self.bright_sl = QSlider(Qt.Horizontal)
        self.bright_sl.setRange(5, 100)
        self.bright_sl.setValue(80)
        self.bright_sl.valueChanged.connect(self._on_bright_changed)
        lay.addWidget(self.bright_lbl)
        lay.addWidget(self.bright_sl)

        self.speed_lbl = QLabel("Animation Speed: 35")
        self.speed_sl = QSlider(Qt.Horizontal)
        self.speed_sl.setRange(1, 100)
        self.speed_sl.setValue(35)
        self.speed_sl.valueChanged.connect(self._on_speed_changed)
        lay.addWidget(self.speed_lbl)
        lay.addWidget(self.speed_sl)

        self.coexist_chk = QCheckBox("Coexist w/ Volume & Alexa (Layer 0)")
        self.coexist_chk.setChecked(True)
        self.coexist_chk.toggled.connect(self._on_coexist_toggled)
        lay.addWidget(self.coexist_chk)

        lay.addWidget(QLabel("<b>Quick Modes</b>"))
        m_grid = QGridLayout()
        m_grid.setSpacing(6)
        modes = [
            ("Solid (#1)", "solid"), ("Per-LED", "exact"), ("Gradient", "gradient"), ("Rainbow", "rainbow"),
            ("Monitor", "monitor"), ("Music", "music"), ("Visualizer", "visualizer"), ("Off", "off"),
            ("Alexa LEDs", "restore"),
        ]
        for idx, (lbl, mode) in enumerate(modes):
            b = QPushButton(lbl)
            b.clicked.connect(lambda _=False, m=mode: self.set_led_mode(m))
            m_grid.addWidget(b, idx // 3, idx % 3)
        lay.addLayout(m_grid)

        more_eff = QPushButton("Browse All 26 Animated Effects →")
        more_eff.setObjectName("Primary")
        more_eff.clicked.connect(lambda: self._switch_page(1))
        lay.addWidget(more_eff)

        sav_hdr = QHBoxLayout()
        sav_hdr.addWidget(QLabel("<b>Saved Presets</b>"))
        sav_hdr.addStretch()
        save_p_btn = QPushButton("+ Save Current")
        save_p_btn.setStyleSheet("padding:3px 8px;font-size:11px;")
        save_p_btn.clicked.connect(self._save_user_preset)
        sav_hdr.addWidget(save_p_btn)
        lay.addLayout(sav_hdr)

        self.saved_presets_grid = QGridLayout()
        self.saved_presets_grid.setSpacing(4)
        lay.addLayout(self.saved_presets_grid)
        lay.addStretch()

        self._render_swatches()
        self.stack.addWidget(page)

    def _build_effects_page(self):
        outer = QWidget()
        o_lay = QVBoxLayout(outer)
        o_lay.setContentsMargins(18, 14, 18, 14)
        o_lay.setSpacing(8)

        hdr_row = QHBoxLayout()
        hdr = QLabel("Effects Gallery")
        hdr.setFont(QFont("sans-serif", 12, QFont.Bold))
        hdr_row.addWidget(hdr)
        hdr_row.addStretch()
        self.use_cur_pal_chk = QCheckBox("Use my palette")
        hdr_row.addWidget(self.use_cur_pal_chk)
        o_lay.addLayout(hdr_row)

        container = QWidget()
        grid = QGridLayout(container)
        grid.setContentsMargins(0, 0, 4, 0)
        grid.setSpacing(8)

        effects = [
            ("Comet", "comet", ["#00e5ff", "#ff00aa"], 50, "Spinning head & trail"),
            ("Aurora", "aurora", ["#00ff87", "#00e5ff", "#7b2cbf", "#00b4d8"], 35, "Northern lights wave"),
            ("Twin Orbit", "meteor", ["#00e5ff", "#ff00aa"], 50, "Dual counter-orbit"),
            ("Ripple", "ripple", ["#00b4d8", "#90e0ef", "#0077b6"], 45, "Concentric ring wave"),
            ("Lava Lamp", "lava", ["#ff4500", "#ff0066", "#7b2cbf"], 30, "Slow glowing blobs"),
            ("Bounce", "bouncing", ["#00e5ff", "#ff00aa"], 45, "Gravity pendulum"),
            ("Starlight", "twinkle", ["#fde68a", "#a5f3fc", "#f9a8d4"], 30, "Soft star twinkles"),
            ("Confetti", "confetti", ["#ff0040", "#ffff00", "#00ff87", "#00e5ff"], 50, "Playful color pops"),
            ("K.I.T.T.", "kitt", ["#ff0022", "#ff4400"], 55, "Knight Rider scanner"),
            ("Plasma", "plasma", ["#ff00aa", "#7b2cbf", "#00e5ff"], 45, "Interference wave"),
            ("Matrix Rain", "matrix", ["#00ff66", "#003311"], 50, "Cascading green drops"),
            ("Thunderstorm", "storm", ["#0a0f2e", "#e0e7ff"], 55, "Electric flashes"),
            ("Campfire", "fire", ["#ff4500", "#ff8c00", "#ffd000"], 40, "Warm ember flicker"),
            ("Candlelight", "candle", ["#ff9e22", "#ff6b00"], 30, "Gentle cozy glow"),
            ("Color Wipe", "wipe", ["#ff0080", "#00e5ff", "#7b2cbf"], 45, "Sequential ring fill"),
            ("Kaleidoscope", "mirror", ["#ff00aa", "#00e5ff", "#00ff87"], 45, "Symmetrical mirror"),
            ("Marquee", "chase", ["#ffd166", "#ef476f", "#06d6a0"], 45, "Chasing 3-LED pulse"),
            ("Fireflies", "sparkle", ["#ffd166", "#06d6a0", "#118ab2"], 45, "Sparkling dots"),
            ("Heartbeat", "pulse", ["#ff0044", "#ff6699"], 35, "Double-beat pulse"),
            ("Synthwave", "spin", ["#ff0080", "#7928ca", "#00e5ff"], 55, "Smooth ring spin"),
            ("Ocean", "breathe", ["#0077b6", "#00b4d8", "#90e0ef"], 25, "Smooth breathing"),
            ("Police", "police", ["#ff0000", "#0044ff"], 50, "Red/blue strobe"),
            ("Sonar Radar", "radar", ["#00ff87", "#00e5ff"], 45, "Sweeping radar & blip"),
            ("DNA Helix", "dna", ["#00e5ff", "#ff00aa"], 45, "Intertwined strands"),
            ("Waterfall", "waterfall", ["#00b4d8", "#0077b6", "#90e0ef"], 45, "Cascading aqua flow"),
            ("Prism", "prism", ["#ff0080", "#00ff87", "#00e5ff"], 40, "Chromatic dispersion"),
        ]

        self.mini_rings: list[MiniRingWidget] = []
        for idx, (title, mode, cols, spd, desc) in enumerate(effects):
            card = QFrame()
            card.setObjectName("SubCard")
            card.setCursor(Qt.PointingHandCursor)
            cl = QHBoxLayout(card)
            cl.setContentsMargins(8, 6, 8, 6)
            cl.setSpacing(8)
            mr = MiniRingWidget(mode, cols)
            self.mini_rings.append(mr)
            cl.addWidget(mr)

            info = QVBoxLayout()
            info.setSpacing(1)
            tl = QLabel(f"<b>{title}</b>")
            tl.setStyleSheet("font-size:12px;")
            dl = QLabel(desc)
            dl.setStyleSheet("font-size:10px;color:#64748B;")
            info.addWidget(tl)
            info.addWidget(dl)
            cl.addLayout(info, 1)

            card.mousePressEvent = lambda _ev, m=mode, c=cols, s=spd: self._on_effect_card_clicked(m, c, s)
            grid.addWidget(card, idx // 2, idx % 2)

        sa = self._wrap_scroll(container)
        o_lay.addWidget(sa, 1)
        self.stack.addWidget(outer)

    def _build_buttons_page(self):
        page = QWidget()
        lay = QVBoxLayout(page)
        lay.setContentsMargins(20, 18, 20, 18)
        lay.setSpacing(12)

        hdr = QLabel("Button Inspector")
        hdr.setFont(QFont("sans-serif", 12, QFont.Bold))
        lay.addWidget(hdr)

        sub = QLabel("Physical Echo Dot buttons are proxied via uinput for custom modes.")
        sub.setWordWrap(True)
        sub.setStyleSheet("color:#64748B;")
        lay.addWidget(sub)

        for title, desc in [
            ("Alexa Action Button", "• Single click: Wake Alexa (or Next track in Music Mode)\n• Double click: Toggle Music Progress Mode\n• Long press (500ms): Toggle Laptop Monitor Mode"),
            ("Mute Button", "• Normal mode: Hardware + software mic mute\n• Music mode: Previous track"),
            ("Volume + / -", "• Normal mode: Echo Dot volume (2x Vol- = Live Music Visualizer)\n• Music mode: Laptop volume ±5%"),
        ]:
            card = QFrame()
            card.setObjectName("SubCard")
            cl = QVBoxLayout(card)
            t = QLabel(f"<b>{title}</b>")
            d = QLabel(desc)
            d.setWordWrap(True)
            d.setStyleSheet("color:#475569;font-size:12px;")
            cl.addWidget(t)
            cl.addWidget(d)
            lay.addWidget(card)

        row = QHBoxLayout()
        b1 = QPushButton("Music Mode")
        b1.setObjectName("Primary")
        b1.clicked.connect(lambda: self.set_led_mode("music"))
        b2 = QPushButton("Monitor Mode")
        b2.clicked.connect(lambda: self.set_led_mode("monitor"))
        b3 = QPushButton("Visualizer")
        b3.clicked.connect(lambda: self.set_led_mode("visualizer"))
        row.addWidget(b1)
        row.addWidget(b2)
        row.addWidget(b3)
        lay.addLayout(row)
        lay.addStretch()
        self.stack.addWidget(page)

    def _build_syscolors_page(self):
        page = QWidget()
        lay = QVBoxLayout(page)
        lay.setContentsMargins(20, 18, 20, 18)
        lay.setSpacing(12)

        hdr = QLabel("System Colors")
        hdr.setFont(QFont("sans-serif", 12, QFont.Bold))
        lay.addWidget(hdr)

        self.sys_btns: dict[str, QPushButton] = {}
        rows = [
            ("Volume Ring", [("volume", "Color")], "volume_step-15"),
            ("Alexa Ring", [("alexa_primary", "Primary"), ("alexa_secondary", "Highlight")], "active-thinking"),
            ("Boot Ring", [("boot_primary", "Primary"), ("boot_secondary", "Highlight")], "boot_0"),
        ]
        for title, keys, preview_pat in rows:
            card = QFrame()
            card.setObjectName("SubCard")
            r = QHBoxLayout(card)
            r.addWidget(QLabel(f"<b>{title}</b>"), 1)
            for k, klbl in keys:
                b = QPushButton(klbl)
                b.setFixedWidth(82)
                b.clicked.connect(lambda _=False, key=k: self._pick_sys_color(key))
                self.sys_btns[k] = b
                r.addWidget(b)
            pb = QPushButton("Preview")
            pb.setFixedWidth(72)
            pb.clicked.connect(lambda _=False, pat=preview_pat: self._preview_sys(pat))
            r.addWidget(pb)
            lay.addWidget(card)

        act = QHBoxLayout()
        app_b = QPushButton("Apply Theme")
        app_b.setObjectName("Primary")
        app_b.clicked.connect(self._apply_sys_theme)
        clr_b = QPushButton("Clear")
        clr_b.clicked.connect(lambda: self._preview_sys("clear"))
        rst_b = QPushButton("Restore Stock")
        rst_b.setObjectName("Danger")
        rst_b.clicked.connect(self._restore_sys_theme)
        act.addWidget(app_b)
        act.addWidget(clr_b)
        act.addWidget(rst_b)
        lay.addLayout(act)

        self.sys_msg = QLabel("")
        self.sys_msg.setStyleSheet("color:#64748B;")
        lay.addWidget(self.sys_msg)
        lay.addStretch()
        self._update_sys_buttons()
        self.stack.addWidget(page)

    def _build_anims_page(self):
        page = QWidget()
        lay = QVBoxLayout(page)
        lay.setContentsMargins(20, 18, 20, 18)
        lay.setSpacing(10)

        hdr = QLabel("All Animations")
        hdr.setFont(QFont("sans-serif", 12, QFont.Bold))
        lay.addWidget(hdr)

        self.anim_search = QLineEdit()
        self.anim_search.setPlaceholderText("Search 265 animations...")
        self.anim_search.textChanged.connect(self._render_anim_list)
        lay.addWidget(self.anim_search)

        self.anim_list = QListWidget()
        self.anim_list.setMaximumHeight(190)
        self.anim_list.currentItemChanged.connect(self._on_anim_selected)
        lay.addWidget(self.anim_list)

        self.anim_title = QLabel("Select an animation")
        lay.addWidget(self.anim_title)

        btn_row = QHBoxLayout()
        p1 = QPushButton("Preview on Dot")
        p1.setObjectName("Primary")
        p1.clicked.connect(self._preview_saved_anim)
        p2 = QPushButton("Preview Unsaved")
        p2.clicked.connect(self._preview_raw_anim)
        p3 = QPushButton("Stop")
        p3.clicked.connect(lambda: self._preview_sys("clear"))
        btn_row.addWidget(p1)
        btn_row.addWidget(p2)
        btn_row.addWidget(p3)
        lay.addLayout(btn_row)

        self.anim_raw = QPlainTextEdit()
        self.anim_raw.setFont(QFont("monospace", 9))
        lay.addWidget(self.anim_raw, 1)

        save_row = QHBoxLayout()
        sb = QPushButton("Save to Dot")
        sb.setObjectName("Primary")
        sb.clicked.connect(self._save_anim)
        rb = QPushButton("Restore Original")
        rb.setObjectName("Danger")
        rb.clicked.connect(self._restore_anim)
        save_row.addWidget(sb)
        save_row.addWidget(rb)
        lay.addLayout(save_row)

        self.anim_msg = QLabel("")
        self.anim_msg.setStyleSheet("color:#64748B;")
        lay.addWidget(self.anim_msg)
        self.stack.addWidget(page)

    def _build_wifi_page(self):
        page = QWidget()
        lay = QVBoxLayout(page)
        lay.setContentsMargins(20, 16, 20, 16)
        lay.setSpacing(10)

        hdr = QLabel("Wi-Fi Manager")
        hdr.setFont(QFont("sans-serif", 12, QFont.Bold))
        lay.addWidget(hdr)

        self.wifi_cur_lbl = QLabel("Status: loading...")
        self.wifi_cur_lbl.setObjectName("SubCard")
        self.wifi_cur_lbl.setWordWrap(True)
        lay.addWidget(self.wifi_cur_lbl)

        scan_row = QHBoxLayout()
        scan_b = QPushButton("Scan Nearby Wi-Fi")
        scan_b.setObjectName("Primary")
        scan_b.clicked.connect(self._wifi_scan)
        saved_b = QPushButton("Refresh Saved")
        saved_b.clicked.connect(self._wifi_saved)
        scan_row.addWidget(scan_b)
        scan_row.addWidget(saved_b)
        lay.addLayout(scan_row)

        self.wifi_list = QListWidget()
        self.wifi_list.setMaximumHeight(165)
        self.wifi_list.itemClicked.connect(self._on_wifi_clicked)
        lay.addWidget(self.wifi_list)

        conn_row = QHBoxLayout()
        self.wifi_ssid_edit = QLineEdit()
        self.wifi_ssid_edit.setPlaceholderText("SSID")
        self.wifi_psk_edit = QLineEdit()
        self.wifi_psk_edit.setPlaceholderText("Password (blank if open)")
        self.wifi_psk_edit.setEchoMode(QLineEdit.Password)
        conn_b = QPushButton("Connect")
        conn_b.setObjectName("Primary")
        conn_b.clicked.connect(self._wifi_connect)
        conn_row.addWidget(self.wifi_ssid_edit, 1)
        conn_row.addWidget(self.wifi_psk_edit, 1)
        conn_row.addWidget(conn_b)
        lay.addLayout(conn_row)

        lay.addWidget(QLabel("<b>Saved Networks</b>"))
        self.wifi_saved_list = QListWidget()
        self.wifi_saved_list.setMaximumHeight(110)
        lay.addWidget(self.wifi_saved_list)

        sv_row = QHBoxLayout()
        sw_b = QPushButton("Switch to Selected")
        sw_b.clicked.connect(self._wifi_switch_saved)
        rm_b = QPushButton("Forget Selected")
        rm_b.setObjectName("Danger")
        rm_b.clicked.connect(self._wifi_remove_saved)
        sv_row.addWidget(sw_b)
        sv_row.addWidget(rm_b)
        lay.addLayout(sv_row)

        self.wifi_msg = QLabel("")
        self.wifi_msg.setStyleSheet("color:#64748B;")
        lay.addWidget(self.wifi_msg)
        lay.addStretch()
        self.stack.addWidget(page)

    def _build_device_page(self):
        page = QWidget()
        lay = QVBoxLayout(page)
        lay.setContentsMargins(20, 18, 20, 18)
        lay.setSpacing(12)

        hdr = QLabel("Device & Services")
        hdr.setFont(QFont("sans-serif", 12, QFont.Bold))
        lay.addWidget(hdr)

        pm = QPixmap("/home/wolly/EchoDot2ndGen.webp")
        if not pm.isNull():
            img_lbl = QLabel()
            img_lbl.setAlignment(Qt.AlignCenter)
            img_lbl.setPixmap(pm.scaled(240, 180, Qt.KeepAspectRatio, Qt.SmoothTransformation))
            lay.addWidget(img_lbl)

        host_row = QHBoxLayout()
        self.host_edit = QLineEdit(self.base_url)
        conn_btn = QPushButton("Connect")
        conn_btn.setObjectName("Primary")
        conn_btn.clicked.connect(self._reconnect_host)
        host_row.addWidget(self.host_edit)
        host_row.addWidget(conn_btn)
        lay.addLayout(host_row)

        self.account_lbl = QLabel("Account: loading...")
        self.account_lbl.setObjectName("SubCard")
        self.account_lbl.setWordWrap(True)
        lay.addWidget(self.account_lbl)

        self.stats_lbl = QLabel("Loading device stats...")
        self.stats_lbl.setObjectName("SubCard")
        self.stats_lbl.setWordWrap(True)
        lay.addWidget(self.stats_lbl)

        svc_grid = QGridLayout()
        for idx, (lbl, svc, act, cls) in enumerate([
            ("Start Alexa", "puffin", "start", ""),
            ("Stop Alexa", "puffin", "stop", ""),
            ("Stop OTA", "ace_otad", "stop", ""),
            ("Reboot Dot", "", "reboot", "Danger"),
        ]):
            b = QPushButton(lbl)
            if cls:
                b.setObjectName(cls)
            b.clicked.connect(lambda _=False, s=svc, a=act: self._svc_action(s, a))
            svc_grid.addWidget(b, idx // 2, idx % 2)
        lay.addLayout(svc_grid)
        lay.addStretch()
        self.stack.addWidget(page)

    def _apply_openlogi_theme(self):
        self.setStyleSheet("""
            QMainWindow, QWidget { background-color: #FFFFFF; color: #0F172A; font-family: system-ui, -apple-system, sans-serif; }
            QFrame#TopBar { background-color: #FFFFFF; border-bottom: 1px solid #E2E8F0; }
            QFrame#Sidebar { background-color: #FFFFFF; border-right: 1px solid #E2E8F0; }
            QFrame#Stage { background-color: #F8FAFC; }
            QFrame#Inspector { background-color: #FFFFFF; border-left: 1px solid #E2E8F0; }
            QFrame#SubCard { background-color: #F8FAFC; border: 1px solid #E2E8F0; border-radius: 10px; padding: 10px; }
            QLabel#HeaderPill { background-color: #F1F5F9; color: #334155; border-radius: 13px; padding: 2px 10px; font-size: 11px; }
            QLabel#ConnPill { background-color: #ECFDF5; color: #059669; border: 1px solid #A7F3D0; border-radius: 13px; padding: 2px 10px; font-size: 11px; font-weight: 600; }
            QPushButton#NavBtn {
                text-align: left;
                background-color: transparent;
                border: none;
                border-radius: 8px;
                padding: 9px 12px;
                color: #475569;
                font-weight: 500;
            }
            QPushButton#NavBtn:hover { background-color: #F1F5F9; color: #0F172A; }
            QPushButton#NavBtn:checked { background-color: #EFF6FF; color: #0F172A; font-weight: 700; }
            QPushButton {
                background-color: #F1F5F9;
                border: 1px solid #E2E8F0;
                border-radius: 8px;
                padding: 7px 10px;
                font-weight: 600;
                color: #0F172A;
            }
            QPushButton:hover { background-color: #E2E8F0; }
            QPushButton#Primary { background-color: #0F172A; color: #FFFFFF; border: none; }
            QPushButton#Primary:hover { background-color: #1E293B; }
            QPushButton#Danger { background-color: #FEE2E2; color: #DC2626; border: 1px solid #FECACA; }
            QPushButton#Danger:hover { background-color: #FECACA; }
            QLineEdit, QPlainTextEdit, QListWidget {
                background-color: #F8FAFC;
                border: 1px solid #E2E8F0;
                border-radius: 8px;
                padding: 6px;
                color: #0F172A;
            }
            QScrollArea { background: transparent; }
        """)

    def _run_api(self, tag: str, path: str, method: str = "GET", payload=None):
        w = ApiWorker(tag, f"{self.base_url}{path}", method, payload)
        w.finished_ok.connect(self._on_api_ok)
        w.finished_err.connect(self._on_api_err)
        w.finished.connect(lambda: self.workers.remove(w) if w in self.workers else None)
        self.workers.append(w)
        w.start()

    def _reconnect_host(self):
        self.base_url = self.host_edit.text().strip().rstrip("/")
        self.hydrated = False
        self._start_stream()
        self.refresh_status()
        self.load_animations()
        self.load_device_info()

    def _start_stream(self):
        if hasattr(self, "stream_thread") and self.stream_thread:
            self.stream_thread.stop()
            self.stream_thread.wait(500)
        self.stream_thread = StreamThread(self.base_url)
        self.stream_thread.frame_received.connect(self.stage.set_leds)
        self.stream_thread.start()

    def refresh_status(self):
        self._run_api("status", "/api/status")

    def load_animations(self):
        self._run_api("anims", "/api/animations")

    def load_device_info(self):
        self._run_api("device", "/api/device")
        self._wifi_saved()

    def _wifi_scan(self):
        self.wifi_msg.setText("Scanning nearby Wi-Fi networks...")
        self._run_api("wifi_scan", "/api/wifi/scan")

    def _wifi_saved(self):
        self._run_api("wifi_saved", "/api/wifi/saved")

    def _on_wifi_clicked(self, item: QListWidgetItem):
        ssid = item.data(Qt.UserRole)
        if ssid:
            self.wifi_ssid_edit.setText(ssid)

    def _wifi_connect(self):
        ssid = self.wifi_ssid_edit.text().strip()
        if not ssid:
            return
        self.wifi_msg.setText(f"Connecting to {ssid}...")
        self._run_api("wifi_conn", "/api/wifi/connect", "POST", {"ssid": ssid, "psk": self.wifi_psk_edit.text()})

    def _wifi_switch_saved(self):
        it = self.wifi_saved_list.currentItem()
        if not it:
            return
        nid = it.data(Qt.UserRole)
        self.wifi_msg.setText("Switching network...")
        self._run_api("wifi_conn", "/api/wifi/connect", "POST", {"id": nid})

    def _wifi_remove_saved(self):
        it = self.wifi_saved_list.currentItem()
        if not it:
            return
        nid = it.data(Qt.UserRole)
        if QMessageBox.question(self, "Forget", "Remove selected saved Wi-Fi network?") == QMessageBox.Yes:
            self._run_api("wifi_rm", "/api/wifi/remove", "POST", {"id": nid})

    def _render_swatches(self):
        while self.swatch_row.count():
            it = self.swatch_row.takeAt(0)
            if it.widget():
                it.widget().deleteLater()
        for idx, col in enumerate(self.palette):
            b = QPushButton(f"#{idx+1}")
            b.setFixedHeight(28)
            b.setStyleSheet(f"background-color:{col};color:#111;font-weight:bold;border-radius:7px;border:1px solid #CBD5E1;")
            b.clicked.connect(lambda _=False, i=idx: self._pick_palette_color(i))
            self.swatch_row.addWidget(b)
        self.grad_bar.set_colors(self.palette)

    def _trigger_live_color(self):
        if self.hydrated and self.cur_mode not in ("alexa", "off", "monitor", "music"):
            m = "exact" if self.cur_mode == "per-led" else self.cur_mode
            self.set_led_mode(m)

    def _pick_palette_color(self, idx: int):
        dlg = QColorDialog(QColor(self.palette[idx]), self)
        dlg.setWindowTitle(f"Pick Color #{idx+1}")
        orig = self.palette[idx]
        def _on_live(col: QColor):
            if col.isValid():
                self.palette[idx] = col.name()
                self._render_swatches()
                self._speed_timer.start(120 if not self.coexist_chk.isChecked() else 350)
        dlg.currentColorChanged.connect(_on_live)
        if dlg.exec() == QColorDialog.Accepted:
            c = dlg.selectedColor()
            if c.isValid():
                self.palette[idx] = c.name()
                self._render_swatches()
                self._trigger_live_color()
        else:
            self.palette[idx] = orig
            self._render_swatches()
            self._trigger_live_color()

    def _add_color(self):
        if len(self.palette) < 12:
            self.palette.append("#00e5ff")
            self._render_swatches()
            self._trigger_live_color()

    def _remove_color(self):
        if len(self.palette) > 1:
            self.palette.pop()
            self._render_swatches()
            self._trigger_live_color()

    def _set_palette(self, cols: list[str]):
        self.palette = list(cols)
        self._render_swatches()
        self._trigger_live_color()

    def _save_user_preset(self):
        name, ok = QInputDialog.getText(self, "Save Preset", "Preset name:")
        if ok and name.strip():
            m = "exact" if self.cur_mode == "per-led" else ("gradient" if self.cur_mode in ("alexa", "off") else self.cur_mode)
            self._run_api("preset_save", "/api/presets/save", "POST", {
                "name": name.strip(),
                "mode": m,
                "colors": self.palette,
                "bright": self.bright_sl.value(),
                "speed": self.speed_sl.value(),
            })

    def _delete_user_preset(self, name: str):
        self._run_api("preset_del", "/api/presets/delete", "POST", {"name": name})

    def _render_saved_presets(self, presets: list[dict]):
        if presets == self._last_presets:
            return
        self._last_presets = presets
        while self.saved_presets_grid.count():
            it = self.saved_presets_grid.takeAt(0)
            if it.widget():
                it.widget().deleteLater()
        for idx, p in enumerate(presets or []):
            name = p.get("name", "")
            box = QWidget()
            bl = QHBoxLayout(box)
            bl.setContentsMargins(0, 0, 0, 0)
            bl.setSpacing(2)
            b = QPushButton(name)
            b.setStyleSheet("padding:4px 8px;font-size:11px;background:#EFF6FF;border:1px solid #BFDBFE;color:#1D4ED8;")
            b.clicked.connect(lambda _=False, pr=p: self._apply_user_preset(pr))
            d = QPushButton("×")
            d.setFixedWidth(22)
            d.setStyleSheet("padding:4px 2px;font-size:11px;background:#FEE2E2;color:#DC2626;border:none;")
            d.clicked.connect(lambda _=False, n=name: self._delete_user_preset(n))
            bl.addWidget(b, 1)
            bl.addWidget(d)
            self.saved_presets_grid.addWidget(box, idx // 3, idx % 3)
            box.show()

    def _apply_user_preset(self, p: dict):
        if p.get("colors"):
            self.palette = list(p["colors"])
            self._render_swatches()
        if p.get("bright"):
            self.bright_sl.blockSignals(True)
            self.bright_sl.setValue(int(p["bright"]))
            self.bright_lbl.setText(f"Brightness: {int(p['bright'])}%")
            self.bright_sl.blockSignals(False)
        if p.get("speed"):
            self.speed_sl.blockSignals(True)
            self.speed_sl.setValue(int(p["speed"]))
            self.speed_lbl.setText(f"Animation Speed: {int(p['speed'])}")
            self.speed_sl.blockSignals(False)
        m = p.get("mode", "gradient")
        self.set_led_mode("exact" if m == "per-led" else m)

    def _on_bright_changed(self, val: int):
        self.bright_lbl.setText(f"Brightness: {val}%")
        if self.hydrated and self.cur_mode not in ("alexa", "off"):
            self._bright_timer.start(80)

    def _on_speed_changed(self, val: int):
        self.speed_lbl.setText(f"Animation Speed: {val}")
        if self.hydrated and self.cur_mode not in ("alexa", "off"):
            self._speed_timer.start(350 if self.coexist_chk.isChecked() else 120)

    def _send_bright(self):
        self._run_api("bright", "/api/led/bright", "POST", {"bright": self.bright_sl.value()})

    def _send_speed(self):
        m = "exact" if self.cur_mode == "per-led" else self.cur_mode
        self.set_led_mode(m)

    def _on_coexist_toggled(self, checked: bool):
        if self.hydrated and self.cur_mode not in ("alexa", "off", "monitor", "music"):
            m = "exact" if self.cur_mode == "per-led" else self.cur_mode
            self.set_led_mode(m)

    def set_led_mode(self, mode: str):
        self._run_api("led", "/api/led", "POST", {
            "mode": mode,
            "colors": self.palette,
            "bright": self.bright_sl.value(),
            "speed": self.speed_sl.value(),
            "coexist": self.coexist_chk.isChecked(),
        })

    def _on_effect_card_clicked(self, mode: str, cols: list[str], spd: int):
        if self.use_cur_pal_chk.isChecked():
            self.set_led_mode(mode)
        else:
            self._apply_anim_preset(mode, cols, spd)

    def _apply_anim_preset(self, mode: str, cols: list[str], spd: int):
        self.palette = list(cols)
        self._render_swatches()
        self.speed_sl.blockSignals(True)
        self.speed_sl.setValue(spd)
        self.speed_lbl.setText(f"Animation Speed: {spd}")
        self.speed_sl.blockSignals(False)
        self.set_led_mode(mode)

    def _svc_action(self, svc: str, act: str):
        if act == "reboot" and QMessageBox.question(self, "Confirm", "Reboot Echo Dot?") != QMessageBox.Yes:
            return
        self._run_api("svc", "/api/service", "POST", {"service": svc, "action": act})

    def _pick_sys_color(self, key: str):
        c = QColorDialog.getColor(QColor(self.sys_colors[key]), self, f"Pick {key}")
        if c.isValid():
            self.sys_colors[key] = c.name()
            self._update_sys_buttons()

    def _update_sys_buttons(self):
        for k, b in self.sys_btns.items():
            c = self.sys_colors.get(k, "#ffffff")
            b.setStyleSheet(f"background-color:{c};color:#111;font-weight:bold;border-radius:7px;border:1px solid #CBD5E1;")

    def _preview_sys(self, pat: str):
        self._run_api("sys_prev", "/api/system-theme/preview", "POST", {"pattern": pat})

    def _apply_sys_theme(self):
        self.sys_msg.setText("Applying theme & restarting ledcontroller...")
        self._run_api("sys_apply", "/api/system-theme/apply", "POST", self.sys_colors)

    def _restore_sys_theme(self):
        if QMessageBox.question(self, "Restore", "Restore stock Fire OS animations?") == QMessageBox.Yes:
            self.sys_msg.setText("Restoring stock...")
            self._run_api("sys_restore", "/api/system-theme/restore", "POST", {})

    def _render_anim_list(self):
        q = self.anim_search.text().strip().lower()
        self.anim_list.clear()
        for a in self.all_anims:
            if q in a["name"].lower():
                lbl = f"{a['name']}  [modified]" if a.get("modified") else a["name"]
                it = QListWidgetItem(lbl)
                it.setData(Qt.UserRole, a["name"])
                self.anim_list.addItem(it)

    def _on_anim_selected(self, item: QListWidgetItem):
        if not item:
            return
        name = item.data(Qt.UserRole)
        self.sel_anim = name
        self.anim_title.setText(f"Selected: <b>{name}</b>")
        self._run_api("anim_get", f"/api/animations/{urllib.parse.quote(name)}")

    def _preview_saved_anim(self):
        if self.sel_anim:
            self._run_api("anim_prev", f"/api/animations/{urllib.parse.quote(self.sel_anim)}/preview", "POST", {})

    def _preview_raw_anim(self):
        self._run_api("anim_prev_raw", "/api/animations/preview-raw", "POST", {"raw": self.anim_raw.toPlainText()})

    def _save_anim(self):
        if self.sel_anim:
            self.anim_msg.setText("Saving...")
            self._run_api("anim_save", f"/api/animations/{urllib.parse.quote(self.sel_anim)}/save", "POST", {"raw": self.anim_raw.toPlainText()})

    def _restore_anim(self):
        if self.sel_anim and QMessageBox.question(self, "Restore", f"Restore stock {self.sel_anim}?") == QMessageBox.Yes:
            self._run_api("anim_restore", f"/api/animations/{urllib.parse.quote(self.sel_anim)}/restore", "POST", {})

    def _on_api_ok(self, tag: str, data):
        if tag == "status" and isinstance(data, dict):
            self.cur_mode = data.get("mode", "alexa")
            self.stage.set_mode(self.cur_mode)
            self.conn_pill.setText("●  Connected")
            self.conn_pill.setStyleSheet("background-color:#ECFDF5;color:#059669;border:1px solid #A7F3D0;border-radius:13px;padding:2px 10px;font-size:11px;font-weight:600;")
            self.stats_lbl.setText(
                f"Uptime: {data.get('uptime_min', 0)}m   |   RAM: {data.get('mem_avail_mb', 0)} / {data.get('mem_total_mb', 0)} MB\n"
                f"Alexa (puffin): {data.get('puffin', 'n/a')}   |   OTA: {data.get('ace_otad', 'n/a')}"
            )
            hs = data.get("host_stats") or {}
            if hs.get("updated_at"):
                self.laptop_pill.setText(
                    f"Laptop {hs.get('temp_c', 0):.0f}°C • CPU {hs.get('cpu', 0):.0f}% • RAM {hs.get('ram', 0):.0f}%"
                )
            if not self.hydrated:
                self.hydrated = True
                if data.get("colors"):
                    self.palette = list(data["colors"])
                    self._render_swatches()
                if data.get("bright"):
                    self.bright_sl.blockSignals(True)
                    self.bright_sl.setValue(int(data["bright"]))
                    self.bright_lbl.setText(f"Brightness: {int(data['bright'])}%")
                    self.bright_sl.blockSignals(False)
                if data.get("speed"):
                    self.speed_sl.blockSignals(True)
                    self.speed_sl.setValue(int(data["speed"]))
                    self.speed_lbl.setText(f"Animation Speed: {int(data['speed'])}")
                    self.speed_sl.blockSignals(False)
                if isinstance(data.get("coexist"), bool):
                    self.coexist_chk.blockSignals(True)
                    self.coexist_chk.setChecked(data["coexist"])
                    self.coexist_chk.blockSignals(False)
                if isinstance(data.get("system_theme"), dict):
                    self.sys_colors.update(data["system_theme"])
                    self._update_sys_buttons()
            self._render_saved_presets(data.get("presets") or [])
        elif tag in ("preset_save", "preset_del") and isinstance(data, dict):
            self._render_saved_presets(data.get("presets") or [])
        elif tag == "led":
            self.refresh_status()
        elif tag == "anims" and isinstance(data, dict):
            self.all_anims = data.get("animations", [])
            self._render_anim_list()
        elif tag == "anim_get" and isinstance(data, dict):
            self.anim_raw.setPlainText(data.get("raw", ""))
            self.anim_msg.setText("Customized" if data.get("modified") else "Stock")
        elif tag == "anim_save":
            self.anim_msg.setText("Saved & restarted ledcontroller!")
            self.load_animations()
        elif tag == "anim_restore" and isinstance(data, dict):
            self.anim_raw.setPlainText(data.get("raw", ""))
            self.anim_msg.setText("Restored stock!")
            self.load_animations()
        elif tag == "sys_apply":
            self.sys_msg.setText("System theme applied!")
        elif tag == "sys_restore" and isinstance(data, dict):
            if isinstance(data.get("theme"), dict):
                self.sys_colors.update(data["theme"])
                self._update_sys_buttons()
            self.sys_msg.setText("Stock animations restored!")
        elif tag == "device" and isinstance(data, dict):
            acc = data.get("account") or {}
            self.account_lbl.setText(
                f"<b>Logged-in Account</b><br>"
                f"User: {acc.get('user_name', 'n/a')}   •   Device: {acc.get('device_name', 'n/a')}<br>"
                f"Country: {acc.get('country', 'n/a')}   •   Region: {acc.get('region', 'n/a')}<br>"
                f"Serial: {data.get('serial', 'n/a')}   •   {data.get('fireos', 'n/a')}"
            )
            w = data.get("wifi") or {}
            self.wifi_cur_lbl.setText(
                f"<b>Connected:</b> {w.get('ssid', 'n/a')}   ({w.get('ip_address', 'n/a')})<br>"
                f"Signal: {w.get('rssi', 'n/a')} dBm   •   {w.get('key_mgmt', 'n/a')}   •   {w.get('freq', 'n/a')} MHz"
            )
        elif tag == "wifi_scan" and isinstance(data, dict):
            self.wifi_list.clear()
            for ap in data.get("networks") or []:
                it = QListWidgetItem(f"{ap.get('ssid')}   ({ap.get('signal')} dBm)   {ap.get('flags', '')}")
                it.setData(Qt.UserRole, ap.get("ssid"))
                self.wifi_list.addItem(it)
            self.wifi_msg.setText(f"Found {self.wifi_list.count()} networks")
        elif tag == "wifi_saved" and isinstance(data, dict):
            self.wifi_saved_list.clear()
            for s in data.get("saved") or []:
                it = QListWidgetItem(f"[{s.get('id')}]  {s.get('ssid')}  {s.get('flags', '')}")
                it.setData(Qt.UserRole, s.get("id"))
                self.wifi_saved_list.addItem(it)
        elif tag == "wifi_conn":
            self.wifi_msg.setText("Connect command sent! Refreshing...")
            QTimer.singleShot(2500, self.load_device_info)
        elif tag == "wifi_rm":
            self.wifi_msg.setText("Network removed")
            self._wifi_saved()

    def _on_api_err(self, tag: str, err: str):
        if tag == "status":
            self.conn_pill.setText("●  Disconnected")
            self.conn_pill.setStyleSheet("background-color:#FEF2F2;color:#DC2626;border:1px solid #FECACA;border-radius:13px;padding:2px 10px;font-size:11px;font-weight:600;")
        elif tag.startswith("sys_"):
            self.sys_msg.setText(f"Error: {err}")
        elif tag.startswith("anim_"):
            self.anim_msg.setText(f"Error: {err}")

    def closeEvent(self, event):
        if hasattr(self, "stream_thread") and self.stream_thread:
            self.stream_thread.stop()
            self.stream_thread.wait(500)
        super().closeEvent(event)


if __name__ == "__main__":
    app = QApplication(sys.argv)
    win = EchoControlWindow()
    win.show()
    sys.exit(app.exec())
