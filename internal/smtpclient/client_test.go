package smtpclient

import (
	"strings"
	"testing"
)

func TestBuildMessageBytesEncodesAndSanitizesHeaders(t *testing.T) {
	body := string(buildMessageBytes("测试发件人 <from@example.com>", []string{"to@example.com"}, Message{
		Subject: "你好\r\nBcc: nope@example.com",
		Text:    "hello",
		Headers: map[string]string{
			"X-Test": "line1\r\nline2",
		},
	}, "回复 <reply@example.com>"))

	checks := []string{
		"From: =?utf-8?",
		"Reply-To: =?utf-8?",
		"Subject: =?utf-8?",
		"X-Test: line1 line2",
	}
	for _, check := range checks {
		if !strings.Contains(body, check) {
			t.Fatalf("buildMessageBytes() missing %q in %q", check, body)
		}
	}
	if strings.Contains(body, "\nBcc:") || strings.Contains(body, "\rBcc:") {
		t.Fatalf("buildMessageBytes() should sanitize injected headers, got %q", body)
	}
}
