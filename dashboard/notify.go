package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"
)

// Message is one notification. Kind is "alert", "resolved", "event" or "test".
type Message struct {
	Kind  string
	Key   string
	Title string
	Text  string
	At    time.Time
}

var kindIcon = map[string]string{"alert": "🔴", "resolved": "✅", "event": "⚠️", "test": "🔔"}

// Notifier delivers messages to Telegram, Discord and a generic JSON webhook. Whatever is
// configured is used; a failing channel never blocks the others.
type Notifier struct {
	cfg        AlertConfig
	hc         *http.Client
	retryDelay time.Duration
}

func newNotifier(cfg AlertConfig) *Notifier {
	return &Notifier{cfg: cfg, hc: &http.Client{Timeout: 20 * time.Second}, retryDelay: 2 * time.Second}
}

// Channels lists the channels that are configured.
func (n *Notifier) Channels() []string {
	var c []string
	if n.cfg.TelegramToken != "" && n.cfg.TelegramChat != "" {
		c = append(c, "telegram")
	}
	if n.cfg.DiscordURL != "" {
		c = append(c, "discord")
	}
	if n.cfg.WebhookURL != "" {
		c = append(c, "webhook")
	}
	return c
}

func (n *Notifier) telegramOn() bool { return n.cfg.TelegramToken != "" && n.cfg.TelegramChat != "" }

// text is what a person reads: an icon, the title and the details.
func (n *Notifier) text(m Message) string {
	var b strings.Builder
	if n.cfg.Name != "" {
		b.WriteString("[" + n.cfg.Name + "] ")
	}
	b.WriteString(kindIcon[m.Kind] + " " + m.Title)
	if m.Text != "" {
		b.WriteString("\n" + m.Text)
	}
	return b.String()
}

func clip(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// ChannelResult is the outcome for one channel.
type ChannelResult struct {
	Channel string
	Err     error
}

// Send delivers m to every configured channel and reports each result.
func (n *Notifier) Send(ctx context.Context, m Message) []ChannelResult {
	if m.At.IsZero() {
		m.At = time.Now()
	}
	var out []ChannelResult
	for _, ch := range n.Channels() {
		var err error
		for attempt := 0; attempt < 3; attempt++ {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					err = ctx.Err()
				case <-time.After(n.retryDelay * time.Duration(attempt)):
				}
				if ctx.Err() != nil {
					break
				}
			}
			if err = n.sendOne(ctx, ch, m); err == nil {
				break
			}
		}
		out = append(out, ChannelResult{ch, err})
	}
	return out
}

func (n *Notifier) sendOne(ctx context.Context, ch string, m Message) error {
	switch ch {
	case "telegram":
		return n.postJSON(ctx, n.cfg.TelegramAPI+"/bot"+n.cfg.TelegramToken+"/sendMessage", map[string]any{
			"chat_id": n.cfg.TelegramChat, "text": clip(n.text(m), 4000), "disable_web_page_preview": true,
		})
	case "discord":
		return n.postJSON(ctx, n.cfg.DiscordURL, map[string]any{
			"content": clip(n.text(m), 1900), "allowed_mentions": map[string]any{"parse": []string{}},
		})
	case "webhook":
		return n.postJSON(ctx, n.cfg.WebhookURL, map[string]any{
			"kind": m.Kind, "key": m.Key, "title": m.Title, "text": m.Text, "name": n.cfg.Name,
			"time": m.At.UTC().Format(time.RFC3339),
		})
	}
	return fmt.Errorf("unknown channel %q", ch)
}

// scrub removes secrets from an error before it is logged or shown: Go puts the whole URL,
// which holds the Telegram bot token, into network errors.
func (n *Notifier) scrub(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	for _, secret := range []string{n.cfg.TelegramToken, n.cfg.DiscordURL, n.cfg.WebhookURL} {
		if secret != "" {
			msg = strings.ReplaceAll(msg, secret, "***")
		}
	}
	return errors.New(msg)
}

func (n *Notifier) postJSON(ctx context.Context, url string, body any) error {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return n.scrub(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "gh-runners-dashboard")
	return n.do(req)
}

func (n *Notifier) do(req *http.Request) error {
	resp, err := n.hc.Do(req)
	if err != nil {
		return n.scrub(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 == 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		return nil
	}
	var e struct {
		Description string `json:"description"` // Telegram
		Message     string `json:"message"`     // Discord
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&e)
	detail := strings.TrimSpace(e.Description + e.Message)
	return n.scrub(fmt.Errorf("HTTP %d %s", resp.StatusCode, detail))
}

// telegramMaxFile is Telegram's limit for files a bot uploads.
const telegramMaxFile = 49 << 20

// SendFile uploads a file to the Telegram chat. It reports "not configured" without error
// so callers can say so.
func (n *Notifier) SendFile(ctx context.Context, name string, data []byte, caption string) (sent bool, err error) {
	if !n.telegramOn() {
		return false, nil
	}
	if len(data) > telegramMaxFile {
		return false, fmt.Errorf("%s is %d MB, more than Telegram accepts (50 MB)", name, len(data)>>20)
	}
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(n.retryDelay * time.Duration(attempt)):
			}
		}
		if err = n.uploadTelegram(ctx, name, data, caption); err == nil {
			return true, nil
		}
	}
	return false, err
}

func (n *Notifier) uploadTelegram(ctx context.Context, name string, data []byte, caption string) error {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("chat_id", n.cfg.TelegramChat)
	_ = w.WriteField("caption", clip(caption, 1000))
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="document"; filename=%q`, name))
	h.Set("Content-Type", "application/gzip")
	part, err := w.CreatePart(h)
	if err != nil {
		return err
	}
	_, _ = part.Write(data)
	if err := w.Close(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.cfg.TelegramAPI+"/bot"+n.cfg.TelegramToken+"/sendDocument", &buf)
	if err != nil {
		return n.scrub(err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("User-Agent", "gh-runners-dashboard")
	hc := &http.Client{Timeout: 3 * time.Minute}
	resp, err := hc.Do(req)
	if err != nil {
		return n.scrub(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var e struct {
			Description string `json:"description"`
		}
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&e)
		return n.scrub(fmt.Errorf("HTTP %d %s", resp.StatusCode, e.Description))
	}
	return nil
}
