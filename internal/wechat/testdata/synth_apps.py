#!/usr/bin/env python3
"""生成合成的其它聊天软件窗口截图和真值（文字行框、对方名字）。

所有内容都是编造的，版式按各软件 Mac 版的大致结构画，不含任何真实聊天。用法：
  python3 synth_apps.py <输出目录>
每个场景写 <name>.png 和 <name>.json：lines 是每行文字的像素框（相当于理想 OCR），
scale 是像素/点，app 是运行中的软件（bundle id 和系统给的名字），
expect 是应读出的名字（title 为空表示这个窗口不该读出名字）。
"""
import json
import sys
from pathlib import Path

from PIL import Image, ImageDraw, ImageFont

FONT = "/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc"
FONT_INDEX = 2  # Noto Sans CJK SC

LIGHT = dict(bar="#E9EAEC", rail="#DFE1E5", list="#FFFFFF", sel="#E5F0FF", sep="#D8D8D8", head="#FFFFFF",
             pane="#F2F3F5", me="#CFE9FF", them="#FFFFFF", text="#1F2329", gray="#8F959E", field="#F0F1F3")
DARK = dict(bar="#1C1D1F", rail="#17181A", list="#1F2023", sel="#2B3A4D", sep="#303136", head="#232427",
            pane="#0F1012", me="#2B5278", them="#26272B", text="#E6E6E6", gray="#85878C", field="#2A2B2F")


class Canvas:
    def __init__(self, theme, w=1000, h=680, scale=2):
        self.t, self.s, self.w, self.h = theme, scale, w, h
        self.img = Image.new("RGB", (w * scale, h * scale), theme["pane"])
        self.d = ImageDraw.Draw(self.img)
        self.lines = []

    def px(self, v):
        return round(v * self.s)

    def rect(self, x0, y0, x1, y1, fill, r=0):
        box = [self.px(x0), self.px(y0), self.px(x1), self.px(y1)]
        if r:
            self.d.rounded_rectangle(box, self.px(r), fill=fill)
        else:
            self.d.rectangle(box, fill=fill)

    def text(self, x, y, s, size, fill, role):
        f = ImageFont.truetype(FONT, self.px(size), index=FONT_INDEX)
        self.d.text((self.px(x), self.px(y)), s, font=f, fill=fill)
        self.lines.append(dict(text=s, box=list(self.d.textbbox((self.px(x), self.px(y)), s, font=f)), role=role))

    def lights(self, y=14):
        for i, c in enumerate(("#FF5F57", "#FEBC2E", "#28C840")):
            self.d.ellipse([self.px(12 + i * 20), self.px(y), self.px(24 + i * 20), self.px(y + 12)], fill=c)

    def column(self, x0, x1, fill, top=0):
        self.rect(x0, top, x1, self.h, fill)
        self.rect(x1, top, x1 + 1, self.h, self.t["sep"])

    def chats(self, x0, x1, top, rows, selected=0):
        """会话列表：每行头像、名字、最后一句、时间。"""
        for i, (name, last, when) in enumerate(rows):
            y = top + i * 62
            if y + 62 > self.h:
                break
            if i == selected:
                self.rect(x0, y, x1, y + 62, self.t["sel"])
            self.d.ellipse([self.px(x0 + 12), self.px(y + 11), self.px(x0 + 52), self.px(y + 51)], fill=self.t["rail"])
            self.text(x0 + 62, y + 11, name, 14, self.t["text"], "list")
            self.text(x0 + 62, y + 33, last, 12, self.t["gray"], "list")
            self.text(x1 - 48, y + 13, when, 11, self.t["gray"], "list")

    def messages(self, x0, x1, top, bottom, said):
        """消息区和输入框：对方在左，我在右。"""
        y = top + 18
        for mine, s in said:
            tw = ImageFont.truetype(FONT, self.px(14), index=FONT_INDEX).getlength(s) / self.s
            bx = x1 - 24 - tw - 24 if mine else x0 + 60
            if not mine:
                self.d.ellipse([self.px(x0 + 16), self.px(y), self.px(x0 + 50), self.px(y + 34)], fill=self.t["rail"])
            self.rect(bx, y, bx + tw + 24, y + 36, self.t["me" if mine else "them"], 10)
            self.text(bx + 12, y + 8, s, 14, self.t["text"], "message")
            y += 52
        self.rect(x0, bottom, x1, self.h, self.t["head"])
        self.rect(x0, bottom, x1, bottom, self.t["sep"])

    def save(self, out, name, app, title, group=False, count=0):
        self.img.save(out / f"{name}.png")
        (out / f"{name}.json").write_text(json.dumps(dict(
            width=self.w * self.s, height=self.h * self.s, scale=self.s, app=app, lines=self.lines,
            expect=dict(title=title, group=group, count=count)), ensure_ascii=False, indent=1) + "\n")


ROWS = [("林晓 Design", "好，周五前给你", "10:21"), ("周老师", "收到", "09:40"), ("同城供应商群", "老吴：明早到货", "昨天"),
        ("Maria Chen", "See you then", "周二"), ("王经理", "合同我看一下", "周一"), ("陈姐", "谢谢", "12/01")]
SAID = [(False, "样品今天能寄出吗"), (True, "下午三点前寄"), (False, "好，单号发我"), (True, "没问题")]


def telegram_light(out):
    """两栏：会话列表、聊天；聊天顶上是名字和「最近上线」，下面有分隔线。"""
    c = Canvas(LIGHT)
    c.column(0, 300, LIGHT["list"])
    c.lights()
    c.rect(76, 12, 288, 40, LIGHT["field"], 14)
    c.text(100, 17, "Search", 13, LIGHT["gray"], "search")
    c.chats(0, 300, 56, ROWS)
    c.rect(301, 0, c.w, 54, LIGHT["head"])
    c.rect(301, 54, c.w, 54, LIGHT["sep"])
    c.text(321, 9, "林晓 Design", 15, LIGHT["text"], "title")
    c.text(321, 31, "last seen recently", 12, LIGHT["gray"], "presence")
    c.messages(301, c.w, 55, c.h - 56, SAID)
    c.text(360, c.h - 38, "Write a message...", 14, LIGHT["gray"], "draft")
    c.save(out, "telegram_light", dict(bundle="ru.keepcoder.Telegram", name="Telegram"), "林晓 Design")


def telegram_info_dark(out):
    """三栏：会话列表、聊天、右侧资料栏；聊天栏比资料栏宽。"""
    c = Canvas(DARK, w=1180)
    c.column(0, 300, DARK["list"])
    c.lights()
    c.rect(76, 12, 288, 40, DARK["field"], 14)
    c.text(100, 17, "Search", 13, DARK["gray"], "search")
    c.chats(0, 300, 56, ROWS, selected=1)
    c.rect(301, 0, 880, 54, DARK["head"])
    c.rect(301, 54, 880, 54, DARK["sep"])
    c.text(321, 9, "周老师", 15, DARK["text"], "title")
    c.text(321, 31, "online", 12, DARK["gray"], "presence")
    c.messages(301, 880, 55, c.h - 56, SAID)
    c.rect(880, 0, 881, c.h, DARK["sep"])
    c.rect(881, 0, c.w, c.h, DARK["list"])
    c.text(901, 16, "User Info", 15, DARK["text"], "info")
    c.text(901, 120, "周老师", 18, DARK["text"], "info")
    c.save(out, "telegram_info_dark", dict(bundle="org.telegram.desktop", name="Telegram"), "周老师")


def whatsapp_dark(out):
    """三栏：图标栏、会话列表、聊天；名字前有头像。"""
    c = Canvas(DARK, w=1100)
    c.column(0, 60, DARK["rail"])
    c.lights()
    c.column(61, 420, DARK["list"])
    c.text(77, 16, "Chats", 20, DARK["text"], "list-head")
    c.rect(77, 52, 408, 84, DARK["field"], 8)
    c.text(110, 59, "Search or start a new chat", 13, DARK["gray"], "search")
    c.chats(61, 420, 96, ROWS, selected=3)
    c.rect(421, 0, c.w, 62, DARK["head"])
    c.d.ellipse([c.px(437), c.px(11), c.px(477), c.px(51)], fill=DARK["sel"])
    c.text(492, 10, "Maria Chen", 16, DARK["text"], "title")
    c.text(492, 34, "click here for contact info", 12, DARK["gray"], "presence")
    c.messages(421, c.w, 62, c.h - 60, [(False, "Can we move it to Friday?"), (True, "Friday works")])
    c.text(480, c.h - 40, "Type a message", 14, DARK["gray"], "draft")
    c.save(out, "whatsapp_dark", dict(bundle="net.whatsapp.WhatsApp", name="WhatsApp"), "Maria Chen")


def lark_light(out):
    """三栏：图标栏、会话列表、聊天；名字下面还有一排页签。"""
    c = Canvas(LIGHT, w=1120)
    c.column(0, 64, LIGHT["rail"])
    c.lights()
    c.column(65, 345, LIGHT["list"])
    c.rect(77, 14, 333, 42, LIGHT["field"], 6)
    c.text(104, 20, "搜索", 13, LIGHT["gray"], "search")
    c.chats(65, 345, 56, ROWS, selected=2)
    c.rect(346, 0, c.w, 92, LIGHT["head"])
    c.rect(346, 92, c.w, 92, LIGHT["sep"])
    c.rect(362, 14, 394, 46, LIGHT["sel"], 8)
    c.text(404, 19, "供应链周会", 16, LIGHT["text"], "title")
    for i, tab in enumerate(("消息", "云文档", "文件")):
        c.text(362 + i * 70, 64, tab, 13, LIGHT["gray"], "tab")
    c.messages(346, c.w, 93, c.h - 110, SAID)
    c.text(362, c.h - 92, "发送给 供应链周会", 14, LIGHT["gray"], "draft")
    c.save(out, "lark_light", dict(bundle="com.electron.lark", name="飞书"), "供应链周会")


def dingtalk_light(out):
    """整窗顶上一条全局栏（中间是搜索框），下面才是三栏。"""
    c = Canvas(LIGHT, w=1080)
    c.column(0, 60, LIGHT["rail"], top=48)
    c.column(61, 341, LIGHT["list"], top=48)
    c.chats(61, 341, 56, ROWS, selected=4)
    c.rect(342, 48, c.w, 104, LIGHT["head"])
    c.rect(342, 104, c.w, 104, LIGHT["sep"])
    c.text(362, 66, "王经理", 16, LIGHT["text"], "title")
    c.messages(342, c.w, 105, c.h - 120, SAID)
    c.rect(0, 0, c.w, 48, LIGHT["bar"])
    c.lights(18)
    c.rect(360, 10, 720, 38, LIGHT["head"], 14)
    c.text(388, 16, "搜索", 13, LIGHT["gray"], "search")
    c.save(out, "dingtalk_light", dict(bundle="com.alibaba.DingTalkMac", name="钉钉"), "王经理")


def qq_group_light(out):
    """群聊：名字后面带人数。"""
    c = Canvas(LIGHT)
    c.column(0, 60, LIGHT["rail"])
    c.lights()
    c.column(61, 321, LIGHT["list"])
    c.rect(73, 14, 309, 42, LIGHT["field"], 6)
    c.text(100, 20, "搜索", 13, LIGHT["gray"], "search")
    c.chats(61, 321, 56, ROWS, selected=2)
    c.rect(322, 0, c.w, 58, LIGHT["head"])
    c.rect(322, 58, c.w, 58, LIGHT["sep"])
    c.text(342, 18, "同城供应商群(128)", 16, LIGHT["text"], "title")
    c.messages(322, c.w, 59, c.h - 130, SAID)
    c.save(out, "qq_group_light", dict(bundle="com.tencent.qq", name="QQ"), "同城供应商群", group=True, count=128)


def messages_light(out):
    """两栏；名字前写着「收件人：」。"""
    c = Canvas(LIGHT, w=920)
    c.column(0, 300, LIGHT["rail"])
    c.lights()
    c.rect(16, 44, 284, 72, LIGHT["field"], 8)
    c.text(44, 50, "搜索", 13, LIGHT["gray"], "search")
    c.chats(0, 300, 84, ROWS, selected=5)
    c.rect(301, 0, c.w, 52, LIGHT["head"])
    c.rect(301, 52, c.w, 52, LIGHT["sep"])
    c.text(321, 16, "收件人：陈姐", 14, LIGHT["text"], "title")
    c.messages(301, c.w, 53, c.h - 56, SAID)
    c.text(340, c.h - 38, "iMessage 信息", 14, LIGHT["gray"], "draft")
    c.save(out, "messages_light", dict(bundle="com.apple.MobileSMS", name="信息"), "陈姐")


def settings_light(out):
    """只有一栏的窗口（设置页）：不该读出名字。"""
    c = Canvas(LIGHT, w=640, h=480)
    c.rect(0, 0, c.w, c.h, LIGHT["head"])
    c.lights()
    c.text(40, 60, "通用", 18, LIGHT["text"], "heading")
    for i, row in enumerate(("开机时启动", "新消息通知", "语言")):
        c.text(40, 110 + i * 44, row, 14, LIGHT["text"], "row")
    c.save(out, "settings_light", dict(bundle="ru.keepcoder.Telegram", name="Telegram"), "")


def main():
    out = Path(sys.argv[1])
    out.mkdir(parents=True, exist_ok=True)
    for scene in (telegram_light, telegram_info_dark, whatsapp_dark, lark_light, dingtalk_light, qq_group_light,
                  messages_light, settings_light):
        scene(out)


if __name__ == "__main__":
    main()
