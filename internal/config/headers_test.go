package config

import (
	"strings"
	"testing"
)

func TestNotificationHeaderValue(t *testing.T) {
	t.Parallel()

	n := Notification{Name: "ntfy", Type: NotifyWebhook}
	files := filesFrom(map[string]string{"/t": "Bearer tk_file\n"})
	env := envFrom(map[string]string{"PRIO": "4"})
	tests := []struct {
		header Header
		want   string
	}{
		{Header{Name: "Authorization", ValueFile: "/t"}, "Bearer tk_file"},
		{Header{Name: "X-Priority", ValueEnv: "PRIO"}, "4"},
		{Header{Name: "X-Title", Value: "deploys"}, "deploys"},
	}
	for _, tt := range tests {
		ref := n.HeaderValue(tt.header)
		if ref.Label != "notification ntfy header "+tt.header.Name {
			t.Errorf("label = %q", ref.Label)
		}
		got, err := ref.Read(env, files)
		if err != nil || got != tt.want {
			t.Errorf("%s = %q, %v; want %q", tt.header.Name, got, err, tt.want)
		}
	}
}

func TestNotificationCheckEndpoint(t *testing.T) {
	t.Parallel()

	secret := []Header{{Name: "Authorization", ValueEnv: "TOKEN"}}
	static := []Header{{Name: "X-Title", Value: "deploys"}}
	tests := []struct {
		name    string
		n       Notification
		url     string
		wantErr bool
	}{
		{"https", Notification{Headers: secret}, "https://ntfy.example.com/t", false},
		{"plain http", Notification{Headers: secret}, "http://ntfy.example.com/t", true},
		{"plain http allowed", Notification{Headers: secret, AllowHTTPAuth: true}, "http://ntfy.example.com/t", false},
		{"loopback", Notification{Headers: secret}, "http://localhost:8080/t", false},
		{"static headers only", Notification{Headers: static}, "http://ntfy.example.com/t", false},
		{"no headers", Notification{}, "http://ntfy.example.com/t", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			tt.n.Name = "ntfy"
			err := tt.n.CheckEndpoint(tt.url)
			if (err != nil) != tt.wantErr {
				t.Fatalf("CheckEndpoint() = %v, want error %t", err, tt.wantErr)
			}
			if err != nil && (strings.Contains(err.Error(), "ntfy.example.com") || !strings.Contains(err.Error(), "notification ntfy url: plain http")) {
				t.Errorf("error = %q, want the label and not the URL", err)
			}
		})
	}
}

func TestHeaderErrorsNeverIncludeValues(t *testing.T) {
	t.Parallel()

	const value = "Bearer tk_s3cr3t\r\nX-Injected: 1"
	c := validCatalog()
	c.Notifications[1].Headers = []Header{
		{Name: "Authorization", Value: value},
		{Name: "X-Doorstep-Event", Value: value},
		{Name: "Content-Type", Value: value, ValueEnv: "X"},
	}
	err := c.Validate()
	if err == nil {
		t.Fatal("Validate() succeeded")
	}
	if strings.Contains(err.Error(), "tk_s3cr3t") {
		t.Errorf("error leaks the header value: %v", err)
	}
	if err := ValidateHeaderValue(value); err == nil || strings.Contains(err.Error(), "tk_s3cr3t") {
		t.Errorf("ValidateHeaderValue() = %v", err)
	}
}
