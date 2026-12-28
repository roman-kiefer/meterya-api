package testsupport

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

func MailpitToken(t *testing.T, email, purpose string) string {
	t.Helper()
	_, text := MailpitMessage(t, email)
	match := regexp.MustCompile(`http://localhost:8080/pilot#` + regexp.QuoteMeta(purpose) + `=([A-Za-z0-9_-]{43})`).FindStringSubmatch(text)
	if len(match) != 2 {
		t.Fatal("missing link")
	}
	return match[1]
}

func MailpitMessage(t *testing.T, email string) (string, string) {
	t.Helper()
	client := http.Client{Timeout: 3 * time.Second}
	const api = "http://mailpit:8025/api/v1/"
	get := func(path string, data any) {
		resp, err := client.Get(api + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(data) != nil {
			t.Fatal("Mailpit read failed", resp.StatusCode)
		}
	}
	for i := 0; i < 60; i++ {
		var list struct{ Messages []struct{ ID string } }
		get("search?query="+url.QueryEscape("to:"+email), &list)
		if len(list.Messages) == 0 {
			time.Sleep(150 * time.Millisecond)
			continue
		}
		id := list.Messages[0].ID
		if id == "" {
			t.Fatal("missing message ID")
		}
		var msg struct {
			Text, Subject string
			To            []struct{ Address string }
		}
		get("message/"+id, &msg)
		req, _ := http.NewRequest("DELETE", api+"messages", strings.NewReader(`{"IDs":["`+id+`"]}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			t.Fatal("Mailpit cleanup failed", resp.StatusCode)
		}
		if len(msg.To) != 1 || msg.To[0].Address != email {
			t.Fatal("unexpected recipient")
		}
		return msg.Subject, msg.Text
	}
	t.Fatal("no message")
	return "", ""
}
