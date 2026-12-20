// The side window: whom the chat in front is with (any chat app) and, of a
// WeChat chat, what recognition reads, both sides; over the user's newest
// takes into any app, each with its text to correct. One
// request, GET /takes/api/side, gives the whole state every pollEvery; a
// correction is POST /takes/api/label, the label the Takes page writes,
// saved by Return or by leaving its text, and a take shows the words its
// correction taught megavoice. The
// key comes as on the Takes page: #k=<key> once, then the tab's
// sessionStorage, sent as X-Megavoice-Key.
"use strict";
(function () {
  var ZH = /^zh/i.test(document.documentElement.lang || "");
  function tr(zh, en) {
    return ZH ? zh : en;
  }
  function localize() {
    if (ZH) return;
    document.querySelectorAll("*").forEach(function (el) {
      Array.prototype.slice.call(el.attributes).forEach(function (a) {
        if (a.name === "data-en") el.textContent = a.value;
        else if (a.name.slice(0, 8) === "data-en-") el.setAttribute(a.name.slice(8), a.value);
      });
    });
  }

  var hashKey = new URLSearchParams(location.hash.slice(1)).get("k");
  if (hashKey) {
    sessionStorage.setItem("megavoice-key", hashKey);
    history.replaceState(null, "", location.pathname + location.search);
  }
  addEventListener("hashchange", function () {
    if (new URLSearchParams(location.hash.slice(1)).get("k")) location.reload();
  });

  var pollEvery = 1500;
  var stopped = false;

  function api(path, body) {
    if (stopped) return Promise.reject(new Error("refused"));
    var init = { cache: "no-store", headers: { "X-Megavoice-Key": sessionStorage.getItem("megavoice-key") || "" } };
    if (body !== undefined) {
      init.method = "POST";
      init.headers["Content-Type"] = "application/json";
      init.body = JSON.stringify(body);
    }
    return fetch("/takes/api/" + path, init).then(function (r) {
      if (r.status === 403) {
        stopped = true;
        sessionStorage.removeItem("megavoice-key");
        throw new Error(tr("这个窗口的钥匙已失效：从菜单栏重新打开它", "This window's key is no longer valid: open it again from the menu bar"));
      }
      return r.text().then(function (s) {
        var j = null;
        try {
          j = JSON.parse(s);
        } catch (x) {}
        if (!r.ok) throw new Error((j && j.error) || s.trim() || r.status + "");
        return j;
      });
    });
  }

  function $(id) {
    return document.getElementById(id);
  }
  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined) e.textContent = text;
    return e;
  }
  function show(node, text) {
    node.hidden = !text;
    node.textContent = text || "";
  }

  // when is a time as the window shows it: the clock today, the date
  // before it on another day.
  function when(iso) {
    var d = new Date(iso);
    if (isNaN(d)) return "";
    var p = function (n) {
      return (n < 10 ? "0" : "") + n;
    };
    var clock = p(d.getHours()) + ":" + p(d.getMinutes());
    return d.toDateString() === new Date().toDateString() ? clock : d.getMonth() + 1 + "/" + d.getDate() + " " + clock;
  }

  // ── the chat ──────────────────────────────────────────────────────────
  var linesKey = "";

  function who(c, l) {
    if (l.side === "me") return tr("我", "Me");
    if (l.sender) return l.sender;
    return c.group ? tr("群成员", "Member") : tr("对方", "Them");
  }

  function renderChat(c) {
    var part = $("chat");
    part.hidden = !c;
    if (!c) return;
    var title = "";
    var note = "";
    if (!c.on) note = tr("微信识别已关闭：在菜单里打开「微信识别」。", "WeChat Recognition is off: switch it on in the menu.");
    else if (!c.access)
      note = tr("请在 系统设置 › 隐私与安全性 › 屏幕录制 里允许本应用，然后重启它。", "Allow Screen Recording for this app in System Settings › Privacy & Security, then restart it.");
    else if (!c.name) note = tr("尚未识别到聊天名称。请将聊天窗口置于前台。", "Chat name not recognized. Bring the conversation to the front.");
    else if (c.group) title = tr("群聊：", "Group: ") + c.name + (c.members ? tr("（" + c.members + " 人）", " (" + c.members + ")") : "");
    else title = tr("正在和「" + c.name + "」聊天", "Chat with " + c.name);
    part.classList.toggle("side-idle", !title);
    // another chat app gives a name alone: the title says which app, and
    // no lines follow
    var wechat = !c.app || c.app === "wechat";
    $("chat-title").textContent = title ? (wechat ? "" : (c.app_name || c.app) + " · ") + title : tr("聊天", "Chat");
    show($("chat-note"), note || (!wechat || c.lines.length ? "" : tr("这个聊天还没有记下内容。", "Nothing kept from this chat yet.")));

    var lines = title ? c.lines : [];
    var key = c.name + "\n" + lines.length + "\n" + (lines.length ? lines[lines.length - 1].at + lines[lines.length - 1].text : "");
    if (key === linesKey) return;
    linesKey = key;
    var ol = $("lines");
    var atEnd = ol.scrollHeight - ol.scrollTop - ol.clientHeight < 24;
    ol.replaceChildren.apply(
      ol,
      lines.map(function (l) {
        var li = el("li", "side-line side-" + (l.side === "me" ? "me" : "them"));
        li.appendChild(el("span", "side-who", who(c, l)));
        li.appendChild(el("span", "side-said", l.kind === "call" ? tr("通话 ", "Call ") + (l.duration || "") : l.text || ""));
        li.title = when(l.at);
        return li;
      })
    );
    ol.hidden = !lines.length;
    if (atEnd) ol.scrollTop = ol.scrollHeight;
  }

  // ── the takes ─────────────────────────────────────────────────────────
  var items = {}; // take id → {li, take, editing}

  function where(t) {
    var g = t.target;
    if (!g) return "";
    if (g.chat && g.chat.name)
      return (g.chat.app === "wechat" ? tr("微信", "WeChat") : g.app || g.chat.app) + " · " + g.chat.name + (g.chat.group ? tr("（群）", " (group)") : "");
    return g.app || g.agent || g.pane || "";
  }

  var stateWords = {
    recording: ["录音中…", "Recording…"],
    transcribing: ["识别中…", "Transcribing…"],
    empty: ["无语音", "No speech"],
    cancelled: ["已取消", "Cancelled"],
    undelivered: ["未送达", "Not delivered"],
  };

  function shown(t) {
    return t.ref || t.text || "";
  }

  function paint(it) {
    var t = it.take;
    var li = it.li;
    var meta = el("p", "side-meta");
    meta.appendChild(el("span", "side-time", when(t.at)));
    var w = where(t);
    if (w) meta.appendChild(el("span", "side-where", w));
    if (t.ref) meta.appendChild(el("span", "side-fixed", tr("✓ 已改", "✓ Corrected")));
    var words = stateWords[t.state];
    var body;
    if (shown(t)) {
      body = el("p", "side-text", shown(t));
      if (words && t.state !== "transcribing" && t.state !== "recording") meta.appendChild(el("span", "side-state", tr(words[0], words[1])));
    } else {
      body = el("p", "side-text side-quiet", words ? tr(words[0], words[1]) : t.state || "");
    }
    var kids = [meta, body];
    if (t.text) {
      var b = el("button", "side-edit", tr("改字", "Correct"));
      b.type = "button";
      b.addEventListener("click", function () {
        edit(it);
      });
      kids.push(b);
    }
    if (t.learned && t.learned.length) {
      var learned = el("p", "side-learned");
      learned.appendChild(el("span", "", tr("已记住", "Learned")));
      t.learned.forEach(function (p) {
        var tag = el("span", "side-tag", p.from + " → " + p.to);
        tag.title = p.fixed
          ? tr("以后识别成前一个词，直接换成后一个词。", "From now on the first word, when recognised, is replaced with the second.")
          : tr("以后识别结果里出现前一个词，会带着后一个词把那句话重听一遍。", "From now on a take that holds the first word is heard again with the second in mind.");
        learned.appendChild(tag);
      });
      kids.push(learned);
    }
    li.classList.remove("side-editing");
    li.replaceChildren.apply(li, kids);
  }

  // A correction saves itself: on Return, and when the keyboard leaves its
  // text for another app, another take or the rest of this window. Esc and
  // Cancel leave the take as it was.
  function edit(it) {
    var t = it.take;
    it.editing = true;
    var area = el("textarea", "side-area");
    area.value = shown(t);
    area.rows = Math.min(8, Math.max(2, Math.ceil(area.value.length / 18)));
    area.setAttribute("aria-label", tr("这句话的正确文字", "The correct text of this take"));
    var err = el("p", "side-err");
    err.hidden = true;
    var cancel = el("button", "side-cancel", tr("取消", "Cancel"));
    cancel.type = "button";
    var closed = false;
    var saving = false;
    function done() {
      closed = true;
      removeEventListener("blur", commit);
      it.editing = false;
      paint(it);
    }
    function commit() {
      if (closed || saving) return;
      var ref = area.value.trim();
      if (!ref || ref === shown(t)) return done();
      saving = true;
      cancel.disabled = area.disabled = true;
      api("label", { id: t.id, ref: ref }).then(
        function () {
          t.ref = ref;
          done();
        },
        function (e) {
          saving = false;
          cancel.disabled = area.disabled = false;
          show(err, e.message);
        }
      );
    }
    // a press on Cancel comes before the text's blur, which would save
    cancel.addEventListener("mousedown", function (e) {
      e.preventDefault();
      done();
    });
    cancel.addEventListener("click", done);
    area.addEventListener("keydown", function (e) {
      if (e.key === "Escape") done();
      // Return ends the correction; while an input method composes, Return is its own
      else if (e.key === "Enter" && !e.shiftKey && !e.isComposing && e.keyCode !== 229) {
        e.preventDefault();
        commit();
      }
    });
    area.addEventListener("blur", commit);
    addEventListener("blur", commit); // the window gives the keyboard to another app
    var row = el("p", "side-actions");
    row.appendChild(cancel);
    row.appendChild(el("span", "side-hint", tr("回车或点别处即保存 · shift+回车换行 · esc 取消", "Return or a click elsewhere saves · shift+Return for a new line · esc cancels")));
    it.li.classList.add("side-editing");
    it.li.replaceChildren(area, err, row);
    area.focus();
    area.setSelectionRange(area.value.length, area.value.length);
  }

  function renderTakes(ts) {
    var ol = $("takes");
    var seen = {};
    var prev = null;
    ts.forEach(function (t) {
      seen[t.id] = true;
      var it = items[t.id];
      if (!it) {
        it = items[t.id] = { li: el("li", "side-take"), take: t, editing: false };
        paint(it);
      } else if (!it.editing && JSON.stringify(it.take) !== JSON.stringify(t)) {
        it.take = t;
        paint(it);
      }
      // newest first, in the server's order
      var want = prev ? prev.nextSibling : ol.firstChild;
      if (it.li !== want) ol.insertBefore(it.li, want);
      prev = it.li;
    });
    Object.keys(items).forEach(function (id) {
      if (!seen[id] && !items[id].editing) {
        items[id].li.remove();
        delete items[id];
      }
    });
    show($("said-note"), ts.length ? "" : tr("还没有语音输入。按住快捷键说话，说过的话会出现在这里。", "No dictation yet. Hold the key and speak: what you say shows here."));
  }

  // ── the loop ──────────────────────────────────────────────────────────
  function tick() {
    api("side?n=30").then(
      function (s) {
        show($("status"), "");
        renderChat(s.chat);
        renderTakes(s.takes || []);
      },
      function (e) {
        show($("status"), stopped ? e.message : tr("连不上 Mega Voice，正在重试…", "Can't reach Mega Voice; trying again…"));
      }
    ).then(function () {
      if (!stopped) setTimeout(tick, pollEvery);
    });
  }

  localize();
  tick();
})();
