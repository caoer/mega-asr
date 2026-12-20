#!/usr/bin/env python3
"""生成合成的 Mac 微信 4.x（复制自 wechat-mac-trial 分支 mac/wechat-trial/tools/，加了通话记录） 窗口截图和真值（文字行框、标题、气泡归属）。

所有内容都是编造的，不含任何真实聊天。用法：
  python3 synth_screens.py <输出目录>
每个场景写 <name>.png 和 <name>.json：lines 是每行文字的像素框（相当于理想 OCR），
scale 是像素/点（Retina 为 2），expect 是解析器应给出的结果。

窗口布局（单位：点）：左侧图标栏 64，会话列表 250（顶上搜索框，每行 64），
右侧聊天区：标题栏 60（标题靠左），消息区，底部输入区 150（工具栏、草稿、「发送(S)」按钮）。
"""
import json
import sys
from pathlib import Path

from PIL import Image, ImageDraw, ImageFont

FONT = "/usr/share/fonts/opentype/noto/NotoSansCJK-Regular.ttc"
FONT_INDEX = 2  # Noto Sans CJK SC

THEMES = {
    "light": dict(side="#E6E6E6", list="#F7F7F7", sel="#DEDEDE", sep="#DADADA", pane="#EDEDED",
                  me="#95EC69", them="#FFFFFF", text="#191919", me_text="#191919", gray="#9A9A9A",
                  avatar=("#C9B79C", "#8FB3D9"), button="#E9E9E9", send="#07C160"),
    "dark": dict(side="#1B1B1B", list="#202020", sel="#2E2E2E", sep="#2A2A2A", pane="#111111",
                 me="#3EB575", them="#2C2C2C", text="#D5D5D5", me_text="#0F0F0F", gray="#7A7A7A",
                 avatar=("#5B4E3D", "#3D5468"), button="#2C2C2C", send="#3EB575"),
}

SIDEBAR, LIST, HEADER, INPUT = 64, 250, 60, 150


class Screen:
    def __init__(self, theme, w=960, h=680, scale=2, **over):
        self.t = dict(THEMES[theme], **over)
        self.s = scale
        self.w, self.h = w, h
        self.img = Image.new("RGB", (w * scale, h * scale), self.t["pane"])
        self.d = ImageDraw.Draw(self.img)
        self.lines = []
        self.bubbles = []
        self.pl = SIDEBAR + LIST + 1  # 聊天区左边（点）
        self.y = HEADER + 20

    def px(self, v):
        return round(v * self.s)

    def font(self, size):
        return ImageFont.truetype(FONT, self.px(size), index=FONT_INDEX)

    def rect(self, x0, y0, x1, y1, fill, r=0):
        box = [self.px(x0), self.px(y0), self.px(x1), self.px(y1)]
        if r:
            self.d.rounded_rectangle(box, self.px(r), fill=fill)
        else:
            self.d.rectangle(box, fill=fill)

    def text(self, x, y, s, size, fill, role, bubble=None):
        f = self.font(size)
        self.d.text((self.px(x), self.px(y)), s, font=f, fill=fill)
        l, t, r, b = self.d.textbbox((self.px(x), self.px(y)), s, font=f)
        self.lines.append(dict(text=s, box=[l, t, r, b], role=role, bubble=bubble))

    def width(self, s, size):
        return self.font(size).getlength(s) / self.s

    def wrap(self, s, size, maxw):
        out, cur = [], ""
        for ch in s:
            if self.width(cur + ch, size) > maxw and cur:
                out.append(cur)
                cur = ch
            else:
                cur += ch
        if cur:
            out.append(cur)
        return out

    def centered(self, s, role):
        x = self.pl + (self.w - self.pl - self.width(s, 12)) / 2
        self.text(x, self.y, s, 12, self.t["gray"], role)
        self.y += 32

    def time_sep(self, s):
        self.centered(s, "time")

    def system(self, s):
        self.centered(s, "system")

    def bubble(self, side, s, sender=None):
        size, lh, padx, pady, av = 14, 20, 12, 9, 36
        pw = self.w - self.pl
        maxw = min(pw * 0.6, 480)
        rows = self.wrap(s, size, maxw)
        tw = max(self.width(r, size) for r in rows)
        bw, bh = tw + 2 * padx, len(rows) * lh + 2 * pady
        top = self.y
        if side == "them":
            self.rect(self.pl + 24, top, self.pl + 24 + av, top + av, self.t["avatar"][1], 4)
            x0 = self.pl + 24 + av + 12
            if sender:
                self.text(x0, top - 2, sender, 12, self.t["gray"], "sender", len(self.bubbles))
                top += 20
            fill, tfill = self.t["them"], self.t["text"]
        else:
            self.rect(self.w - 24 - av, top, self.w - 24, top + av, self.t["avatar"][0], 4)
            x0 = self.w - 24 - av - 12 - bw
            fill, tfill = self.t["me"], self.t["me_text"]
        self.rect(x0, top, x0 + bw, top + bh, fill, 4)
        for i, r in enumerate(rows):
            self.text(x0 + padx, top + pady + i * lh, r, size, tfill, side, len(self.bubbles))
        self.bubbles.append(dict(side="ME" if side == "me" else "PARTNER", sender=sender))
        self.y = top + max(bh, av) + 16

    def call(self, side, s):
        """通话记录：气泡里先是电话图标，再是「通话时长 mm:ss」。"""
        size, lh, padx, pady, av, icon = 14, 20, 12, 9, 36, 16
        bw, bh = icon + 6 + self.width(s, size) + 2 * padx, lh + 2 * pady
        top = self.y
        if side == "them":
            self.rect(self.pl + 24, top, self.pl + 24 + av, top + av, self.t["avatar"][1], 4)
            x0 = self.pl + 24 + av + 12
            fill, tfill = self.t["them"], self.t["text"]
        else:
            self.rect(self.w - 24 - av, top, self.w - 24, top + av, self.t["avatar"][0], 4)
            x0 = self.w - 24 - av - 12 - bw
            fill, tfill = self.t["me"], self.t["me_text"]
        self.rect(x0, top, x0 + bw, top + bh, fill, 4)
        ix, iy = x0 + padx, top + pady + 2
        self.d.ellipse([self.px(ix), self.px(iy), self.px(ix + icon), self.px(iy + icon)], outline=tfill, width=max(1, self.px(1.5)))
        self.text(ix + icon + 6, top + pady, s, size, tfill, side, len(self.bubbles))
        self.bubbles.append(dict(side="ME" if side == "me" else "PARTNER", sender=None, kind="call"))
        self.y = top + max(bh, av) + 16

    def chrome(self, title, chats, selected, draft=None, pane_chat=True):
        """画四周：标题栏盖住滚出去的消息，输入区盖住底部；左侧图标栏和会话列表。"""
        t, w, h = self.t, self.w, self.h
        self.rect(self.pl, 0, w, HEADER, t["pane"])
        self.lines = [l for l in self.lines if l["box"][1] >= self.px(HEADER)]
        self.rect(self.pl, HEADER, w, HEADER, t["sep"])
        if title:
            self.text(self.pl + 24, 19, title, 16, t["text"], "title")
        for i in range(3):
            cx = w - 40 + i * 7
            self.rect(cx, 29, cx + 3, 32, t["text"], 1.5)
        if pane_chat:
            top = h - INPUT
            self.rect(self.pl, top, w, h, t["pane"])
            self.lines = [l for l in self.lines if l["box"][3] <= self.px(top) or l["role"] == "title"]
            self.rect(self.pl, top, w, top, t["sep"])
            for i in range(4):  # 工具栏图标
                x = self.pl + 20 + i * 34
                self.d.ellipse([self.px(x), self.px(top + 12), self.px(x + 20), self.px(top + 32)],
                               outline=t["gray"], width=max(1, self.px(1.5)))
            if draft:
                self.text(self.pl + 20, top + 44, draft, 14, t["text"], "draft")
            self.rect(w - 110, h - 46, w - 20, h - 14, t["button"], 4)
            self.text(w - 65 - self.width("发送(S)", 14) / 2, h - 39, "发送(S)", 14, t["send"], "send")
        # 图标栏：红绿灯 + 几个图标
        self.rect(0, 0, SIDEBAR, h, t["side"])
        for i, c in enumerate(("#FF5F57", "#FEBC2E", "#28C840")):
            x = 12 + i * 20
            self.d.ellipse([self.px(x), self.px(14), self.px(x + 12), self.px(26)], fill=c)
        self.rect(14, 44, 50, 80, t["avatar"][0], 6)
        for i in range(4):
            self.rect(22, 110 + i * 50, 42, 130 + i * 50, t["gray"], 4)
        # 会话列表
        x0 = SIDEBAR
        self.rect(x0, 0, x0 + LIST, h, t["list"])
        self.rect(x0 + LIST, 0, x0 + LIST + 1, h, t["sep"])
        self.rect(x0 + 12, 18, x0 + LIST - 44, 44, t["sel"], 6)
        self.text(x0 + 36, 23, "搜索", 13, t["gray"], "list")
        self.rect(x0 + LIST - 36, 18, x0 + LIST - 12, 44, t["sel"], 6)
        for i, (name, msg, when) in enumerate(chats):
            y = 60 + i * 64
            if y + 64 > h:
                break
            if name == selected:
                self.rect(x0, y, x0 + LIST, y + 64, t["sel"])
            self.rect(x0 + 12, y + 12, x0 + 52, y + 52, t["avatar"][i % 2], 4)
            self.text(x0 + 62, y + 12, name, 14, t["text"], "list")
            self.text(x0 + 62, y + 35, msg, 12, t["gray"], "list")
            self.text(x0 + LIST - 12 - self.width(when, 11), y + 14, when, 11, t["gray"], "list")


CHATS = [
    ("门店运营群", "老周：三点", "10:21"),
    ("李经理（鑫源五金）", "到了给你打电话", "09:12"),
    ("Sunny 小王", "对，我改一下", "昨天"),
    ("周总", "好的", "星期二"),
    ("家里人", "二哥：我去车站接你", "星期日"),
    ("陈工", "好，发我一下", "12/01"),
    ("文件传输助手", "[文件]", "11/28"),
    ("订阅号消息", "今日行情", "11/27"),
    ("物流小张", "已发出", "11/25"),
    ("财务部", "发票已开", "11/20"),
]


def visible_bubbles(s):
    """被标题栏盖住的气泡只保留可见的行；整个被盖住的不算。发言人名被盖住时记为未知。"""
    out = []
    for i, b in enumerate(s.bubbles):
        rows = [l["text"] for l in s.lines if l["bubble"] == i and l["role"] in ("me", "them")]
        if rows:
            seen_sender = any(l["bubble"] == i and l["role"] == "sender" for l in s.lines)
            out.append(dict(side=b["side"], text="".join(rows), sender=b["sender"] if seen_sender else None))
            if b.get("kind"):
                out[-1]["kind"] = b["kind"]
    return out


def build(out):
    out.mkdir(parents=True, exist_ok=True)
    scenes = []

    s = Screen("light")
    s.time_sep("昨天 21:07")
    s.bubble("them", "王总，明天上午十点的样品还按原计划送到仓库吗？")
    s.bubble("me", "按原计划，十点前到。")
    s.bubble("them", "好的")
    s.bubble("me", "好的")
    s.time_sep("09:12")
    s.bubble("me", "到了给你打电话")
    s.chrome("李经理（鑫源五金）", CHATS, "李经理（鑫源五金）")
    scenes.append((s, "one_to_one_remark_light", dict(chat=True, title="李经理（鑫源五金）", group=False, count=None)))

    # 右侧工具按钮被 OCR 读成更高的字母，左侧中英混排的名字仍应胜出。
    s = Screen("light")
    s.bubble("them", "周五再核对清单")
    s.chrome("云杉 Studio", CHATS, None)
    s.text(s.w - 124, 10, "Q  G", 24, s.t["text"], "toolbar")
    scenes.append((s, "title_toolbar_light", dict(chat=True, title="云杉 Studio", group=False, count=None)))

    # 更大的窗口，聊天区底色 #F5F5F5：白气泡与底色只差一点（最难分的情况）
    s = Screen("light", w=1200, h=800, pane="#F5F5F5")
    s.time_sep("周二 18:40")
    s.bubble("me", "Sunny 你好，报价单 v3 已经发你邮箱了，麻烦看一下第 4 页的运费。")
    s.bubble("them", "收到，我晚点看")
    s.bubble("them", "运费那里是不是少算了 2 箱？")
    s.bubble("me", "对，我改一下")
    s.chrome("Sunny 小王", CHATS, "Sunny 小王")
    scenes.append((s, "one_to_one_nickname_light", dict(chat=True, title="Sunny 小王", group=False, count=None)))

    s = Screen("light")
    s.time_sep("上午 10:02")
    s.bubble("them", "今天下午的盘点几点开始？", sender="店长阿梅")
    s.bubble("them", "三点", sender="老周")
    s.bubble("me", "我三点前到，冷柜那排我来点。")
    s.system("“老周”邀请“小林”加入了群聊")
    s.bubble("them", "大家好，我是新来的小林", sender="小林")
    s.bubble("me", "欢迎")
    s.chrome("门店运营群(28)", CHATS, "门店运营群")
    scenes.append((s, "group_light", dict(chat=True, title="门店运营群", group=True, count=28)))

    s = Screen("dark")
    s.time_sep("星期日 20:15")
    s.bubble("them", "周末回来吃饭吗", sender="妈妈")
    s.bubble("me", "回，周六中午到")
    s.bubble("them", "我去车站接你", sender="二哥")
    s.bubble("me", "不用，我打车")
    s.chrome("家里人(5)", CHATS, "家里人")
    scenes.append((s, "group_dark", dict(chat=True, title="家里人", group=True, count=5)))

    # 非 Retina 外接屏（1 像素 = 1 点），输入框里有还没发出的草稿
    s = Screen("dark", scale=1)
    s.bubble("them", "这周的数据我整理好了")
    s.bubble("me", "好，发我一下，我对一下上周的口径，看看差在哪里。")
    s.chrome("陈工", CHATS, "陈工", draft="草稿：明天上午再对一遍")
    scenes.append((s, "one_to_one_dark_1x", dict(chat=True, title="陈工", group=False, count=None)))

    s = Screen("light")
    s.y = HEADER - 30  # 第一个气泡被标题栏截掉一部分
    s.bubble("them", "上次说的那个方案我又想了一下，主要有三个问题：第一是交期，第二是包装，第三是付款方式能不能改成月结，"
                     "另外样品的颜色也要再确认一次。")
    s.bubble("me", "交期可以提前三天；包装按你们的标准来；月结要跟财务确认，我明天给你答复。")
    s.bubble("them", "行")
    s.time_sep("14:30")
    s.bubble("me", "财务那边同意月结了，合同第 7 条我改好了，你看看有没有问题，没问题我们就按这个版本签。"
                   "另外第 9 条的违约金我按你上次说的改成了千分之五，你也一起看一下。")
    s.bubble("them", "我看一下，有问题再找你，另外发票抬头用新公司的名字。")
    s.bubble("me", "好的")
    s.chrome("周总", CHATS, "周总")
    scenes.append((s, "long_chat_light", dict(chat=True, title="周总", group=False, count=None)))

    # 通话记录：图标加「通话时长」，是通话，不是消息
    s = Screen("light")
    s.time_sep("今天 08:05")
    s.bubble("them", "明天几点到？")
    s.call("me", "通话时长 03:25")
    s.call("them", "通话时长 00:41")
    s.bubble("me", "路上注意安全，到了说一声。")
    s.chrome("物流小张", CHATS, "物流小张")
    scenes.append((s, "call_record_light", dict(chat=True, title="物流小张", group=False, count=None)))

    # 反例：通讯录里的联系人名片（没有输入区），不是聊天页
    s = Screen("light")
    s.text(s.pl + 180, 200, "周总", 22, s.t["text"], "card")
    s.text(s.pl + 180, 236, "微信号：zhou_demo", 13, s.t["gray"], "card")
    s.text(s.pl + 180, 260, "地区：浙江 杭州", 13, s.t["gray"], "card")
    s.rect(s.pl + 180, 320, s.pl + 290, 352, "#07C160", 4)
    s.text(s.pl + 207, 326, "发消息", 14, "#FFFFFF", "card")
    s.chrome(None, CHATS, None, pane_chat=False)
    scenes.append((s, "contact_card_light", dict(chat=False)))

    # 反例：没有打开任何聊天（右侧空白）
    s = Screen("dark")
    s.chrome(None, CHATS, None, pane_chat=False)
    scenes.append((s, "no_chat_dark", dict(chat=False)))

    for s, name, expect in scenes:
        if expect["chat"]:
            expect["bubbles"] = visible_bubbles(s)
        s.img.save(out / f"{name}.png", optimize=True)
        lines = [dict(text=l["text"], box=[round(v) for v in l["box"]], role=l["role"]) for l in s.lines]
        (out / f"{name}.json").write_text(json.dumps(
            dict(width=s.img.width, height=s.img.height, scale=s.s, lines=lines, expect=expect),
            ensure_ascii=False, indent=1) + "\n")
        print(out / f"{name}.png")


if __name__ == "__main__":
    build(Path(sys.argv[1]))
