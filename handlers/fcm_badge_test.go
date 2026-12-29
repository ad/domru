package handlers

import (
	"github.com/ad/domru/config"
	"github.com/ad/domru/fcm"
	"strings"
	"testing"
)

func TestFCMBadge(t *testing.T) {
	for _, tc := range []struct {
		status        *fcm.Status
		label, detail string
	}{
		{nil, "FCM не запущен", "уведомления"},
		{&fcm.Status{Phase: "healthy", LastErrorClass: "gcm_register_error"}, "Ошибка регистрации FCM", "автоматически"},
		{&fcm.Status{Phase: "open", LastErrorClass: "gcm_register_error"}, "FCM на паузе", "попытку"},
		{&fcm.Status{Connected: true, BindingPending: true}, "FCM ждёт привязки", "оператор"},
		{&fcm.Status{Connected: true}, "FCM подключён", ""},
	} {
		_, _, _, label, detail := fcmBadge(config.Account{Enabled: true}, tc.status)
		if label != tc.label || !strings.Contains(detail, tc.detail) {
			t.Errorf("got %q %q for %+v", label, detail, tc.status)
		}
	}
}
