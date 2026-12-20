package wechat

import (
	"cmp"
	"strings"
)

// App is a chat app: one whose window in front names whom the chat is
// with. Key is what a take's record calls it; Name is the app as macOS
// names it on this Mac.
type App struct {
	Key  string
	Name string
}

// WeChat is WeChat's key: the one app whose messages are read too.
const WeChat = "wechat"

// apps are the chat apps whose window in front is read, each by its
// bundle ids and by the names macOS gives it (an app is matched by name
// when its bundle id is another build's). An app joins the list when its
// reader names the chats of its real window right: PaneTitle reads a
// picture of any app's window for `megavoice wechat check --app`.
var apps = []struct {
	key     string
	bundles []string
	names   []string
}{
	{WeChat, []string{"com.tencent.xinWeChat"}, []string{"微信", "WeChat"}},
}

// AppOf is the chat app a running app is, by its bundle id, else by the
// name macOS gives it; ok is false for an app that is none.
func AppOf(bundle, name string) (a App, ok bool) {
	name = strings.TrimSpace(name)
	for _, e := range apps {
		for _, b := range e.bundles {
			if b == bundle {
				return App{Key: e.key, Name: cmp.Or(name, e.names[0])}, true
			}
		}
	}
	for _, e := range apps {
		for _, n := range e.names {
			if name != "" && strings.EqualFold(n, name) {
				return App{Key: e.key, Name: name}, true
			}
		}
	}
	return App{}, false
}

// is reports whether text is the app's own name: a title bar's or a
// window's, never a chat's.
func (a App) is(text string) bool {
	text = strings.TrimSpace(text)
	if text != "" && strings.EqualFold(text, a.Name) {
		return true
	}
	for _, e := range apps {
		if e.key != a.Key {
			continue
		}
		for _, n := range e.names {
			if strings.EqualFold(n, text) {
				return true
			}
		}
	}
	return false
}
