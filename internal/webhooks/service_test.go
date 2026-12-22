package webhooks_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/android-sms-gateway/at-gateway/internal/devices"
	"github.com/android-sms-gateway/at-gateway/internal/settings"
	"github.com/android-sms-gateway/at-gateway/internal/storage"
	"github.com/android-sms-gateway/at-gateway/internal/webhooks"
	"github.com/android-sms-gateway/client-go/smsgateway"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/uptrace/bun"
	"go.uber.org/zap"
)

const testFixtureSigningKey = "webhooks-test-key"

// newSettingsFacade builds the module settings facade over the test
// database: an empty settings table unless a test seeds rows, so Run keeps
// the configured defaults.
func newSettingsFacade(db *bun.DB, config webhooks.Config) *webhooks.Settings {
	return webhooks.NewSettings(settings.Scoped(settings.NewRepository(db), "webhooks"), config)
}

// newService builds the T1 persistence graph (see newPersistence) plus the
// storage-backed devices service, then returns a registry-only
// *webhooks.Service together with the devices service so tests can read the
// local device id that Replace validates supplied deviceIds against.
func newService(t *testing.T) (*webhooks.Service, *devices.Service) {
	svc, devicesSvc, _ := newServiceFixture(t, webhooks.Config{
		RetryCount: 0,
		SigningKey: testFixtureSigningKey,
		Queue: webhooks.QueueConfig{
			BatchSize:              0,
			RequestTimeout:         0,
			DialTimeout:            0,
			RetryBaseDelay:         0,
			IdleDelay:              0,
			StuckProcessingTimeout: 0,
			CleanupRetention:       0,
		},
	})
	return svc, devicesSvc
}

func newServiceFixture(
	t *testing.T,
	config webhooks.Config,
) (*webhooks.Service, *devices.Service, *webhooks.Repository) {
	t.Helper()

	repo, _, db := newPersistence(t)

	storageSvc, err := storage.NewService(
		storage.Config{Path: filepath.Join(t.TempDir(), "storage.json")},
		zap.NewNop(),
	)
	if err != nil {
		t.Fatalf("create storage service: %v", err)
	}

	devicesSvc := devices.NewService(devices.Config{Name: "test-device"}, storageSvc, zap.NewNop())
	metrics := newTestMetrics()
	service, err := webhooks.NewService(
		config,
		repo,
		devicesSvc,
		storageSvc,
		newSettingsFacade(db, config),
		metrics,
		zap.NewNop(),
	)
	if err != nil {
		t.Fatalf("create webhooks service: %v", err)
	}

	return service, devicesSvc, repo
}

func newTestMetrics() *webhooks.Metrics {
	return webhooks.NewTestMetrics(prometheus.NewRegistry())
}

func newWebhookDTO(id string, deviceID *string, url string, event smsgateway.WebhookEvent) *smsgateway.Webhook {
	return &smsgateway.Webhook{
		ID:       id,
		DeviceID: deviceID,
		URL:      url,
		Event:    event,
	}
}

// TestReplace_InvalidEvent pins AC2 event validation: unknown or empty event
// types are rejected with ErrInvalidEvent and nothing is persisted, across
// three distinct invalid inputs.
func TestReplace_InvalidEvent(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		event smsgateway.WebhookEvent
	}{
		{"empty event", ""},
		{"unknown event", "bogus:event"},
		{"case variant rejected", "SMS:RECEIVED"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			svc, _ := newService(t)
			ctx := context.Background()

			webhook := newWebhookDTO("", nil, "https://example.com/hook", tt.event)
			err := svc.Replace(ctx, webhook)
			if !errors.Is(err, webhooks.ErrInvalidEvent) {
				t.Fatalf("replace error = %v, want ErrInvalidEvent", err)
			}

			got, selectErr := svc.Select(ctx)
			if selectErr != nil {
				t.Fatalf("select: %v", selectErr)
			}
			if len(got) != 0 {
				t.Fatalf("registry has %d webhooks after rejected replace, want 0", len(got))
			}
		})
	}
}

// TestReplace_ForeignDeviceID pins owner rule 2 device ownership: a non-empty
// deviceId that differs from the local device is rejected with
// ErrDeviceNotFound across three distinct foreign ids, and nothing is
// persisted.
func TestReplace_ForeignDeviceID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		foreign string
	}{
		{"short foreign id", "other-device"},
		{"nanoid-shaped foreign id", "PyDmBQZZXYmyxMwED8Fzy"},
		{"another foreign id", "dev-999"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			svc, _ := newService(t)
			ctx := context.Background()

			foreign := tt.foreign
			webhook := newWebhookDTO("", &foreign, "https://example.com/hook", smsgateway.WebhookEventSmsReceived)
			err := svc.Replace(ctx, webhook)
			if !errors.Is(err, webhooks.ErrDeviceNotFound) {
				t.Fatalf("replace error = %v, want ErrDeviceNotFound", err)
			}

			got, selectErr := svc.Select(ctx)
			if selectErr != nil {
				t.Fatalf("select: %v", selectErr)
			}
			if len(got) != 0 {
				t.Fatalf("registry has %d webhooks after rejected replace, want 0", len(got))
			}
		})
	}
}

// TestReplace_NilOrEmptyDeviceIDStoresNull pins owner rule 1: a nil or
// empty-string deviceId registers for ALL devices - stored as nil (SQL
// NULL), NEVER the local device id - and the dto is normalized to nil so the
// 201 echo carries deviceId null.
func TestReplace_NilOrEmptyDeviceIDStoresNull(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		deviceID *string
	}{
		{"nil device id", nil},
		{"empty device id", new(string)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			svc, devicesSvc := newService(t)
			ctx := context.Background()
			localID := devicesSvc.Get().ID

			webhook := newWebhookDTO("", tt.deviceID, "https://example.com/hook", smsgateway.WebhookEventSmsReceived)
			if err := svc.Replace(ctx, webhook); err != nil {
				t.Fatalf("replace: %v", err)
			}
			if webhook.ID == "" {
				t.Fatal("replace did not mutate webhook.ID, want generated nanoid")
			}
			if webhook.DeviceID != nil {
				t.Fatalf("echo DeviceID = %q, want nil (never filled with local %q)", *webhook.DeviceID, localID)
			}

			got, err := svc.Select(ctx)
			if err != nil {
				t.Fatalf("select: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("select returned %d webhooks, want 1", len(got))
			}
			if got[0].DeviceID != nil {
				t.Fatalf(
					"selected DeviceID = %q, want nil (registered for all devices; local was %q)",
					*got[0].DeviceID,
					localID,
				)
			}
			if got[0].ID != webhook.ID {
				t.Fatalf("selected ID = %q, want %q", got[0].ID, webhook.ID)
			}
		})
	}
}

// TestReplace_MatchingLocalDeviceIDAccepted verifies a non-empty deviceId equal
// to the local device id is accepted, stored, and echoed back on the dto.
func TestReplace_MatchingLocalDeviceIDAccepted(t *testing.T) {
	t.Parallel()

	svc, devicesSvc := newService(t)
	ctx := context.Background()
	localID := devicesSvc.Get().ID

	webhook := newWebhookDTO("w-local", &localID, "https://example.com/hook", "sms:sent")
	if err := svc.Replace(ctx, webhook); err != nil {
		t.Fatalf("replace with local device id: %v", err)
	}
	if webhook.DeviceID == nil || *webhook.DeviceID != localID {
		t.Fatalf("echo DeviceID = %v, want %q", webhook.DeviceID, localID)
	}

	got, err := svc.Select(ctx)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("select returned %d webhooks, want 1", len(got))
	}
	if got[0].DeviceID == nil || *got[0].DeviceID != localID {
		t.Fatalf("selected DeviceID = %v, want %q", got[0].DeviceID, localID)
	}
}

// TestReplace_IDGeneration pins AC2 sole-generator behaviour: an empty ID is
// replaced with a generated nanoid (mutating the input for server 201-echo
// parity) while a supplied ID is preserved exactly.
func TestReplace_IDGeneration(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		suppliedID string
		wantMutate bool
	}{
		{"empty id generates nanoid", "", true},
		{"supplied id preserved", "supplied-id-1", false},
		{"second supplied id preserved", "w-explicit-2", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			svc, _ := newService(t)
			ctx := context.Background()

			webhook := newWebhookDTO(tt.suppliedID, nil, "https://example.com/hook", smsgateway.WebhookEventSmsReceived)
			if err := svc.Replace(ctx, webhook); err != nil {
				t.Fatalf("replace: %v", err)
			}

			if tt.wantMutate {
				if webhook.ID == "" {
					t.Fatal("webhook.ID still empty, want generated nanoid")
				}
				if len(webhook.ID) > 36 {
					t.Fatalf("generated ID length = %d, want <= 36 (wire max)", len(webhook.ID))
				}
			} else if webhook.ID != tt.suppliedID {
				t.Fatalf("webhook.ID = %q, want supplied %q", webhook.ID, tt.suppliedID)
			}

			got, err := svc.Select(ctx)
			if err != nil {
				t.Fatalf("select: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("select returned %d webhooks, want 1", len(got))
			}
			if got[0].ID != webhook.ID {
				t.Fatalf("selected ID = %q, want %q", got[0].ID, webhook.ID)
			}
		})
	}
}

// TestReplace_DoesNotEnforceHTTPS pins AC3: the service accepts plain http and
// even an empty URL - the http_url gate belongs to the edge validator, and
// client-go Webhook.Validate() is never called here.
func TestReplace_DoesNotEnforceHTTPS(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		url  string
	}{
		{"https accepted", "https://example.com/hook"},
		{"plain http accepted", "http://127.0.0.1:9099/hook"},
		{"empty url deferred to edge", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			svc, _ := newService(t)
			ctx := context.Background()

			webhook := newWebhookDTO("", nil, tt.url, smsgateway.WebhookEventSystemPing)
			if err := svc.Replace(ctx, webhook); err != nil {
				t.Fatalf("replace with url %q: %v", tt.url, err)
			}

			got, err := svc.Select(ctx)
			if err != nil {
				t.Fatalf("select: %v", err)
			}
			if len(got) != 1 {
				t.Fatalf("select returned %d webhooks, want 1", len(got))
			}
			if got[0].URL != tt.url {
				t.Fatalf("selected URL = %q, want %q", got[0].URL, tt.url)
			}
		})
	}
}

// TestReplace_UpsertByGeneratedID proves repeated Replace calls with the same
// (generated or supplied) id keep a single registry row and refresh its fields.
func TestReplace_UpsertByGeneratedID(t *testing.T) {
	t.Parallel()

	svc, _ := newService(t)
	ctx := context.Background()

	first := newWebhookDTO("", nil, "https://example.com/first", smsgateway.WebhookEventSmsReceived)
	if err := svc.Replace(ctx, first); err != nil {
		t.Fatalf("first replace: %v", err)
	}

	second := newWebhookDTO(first.ID, nil, "https://example.com/second", "sms:sent")
	if err := svc.Replace(ctx, second); err != nil {
		t.Fatalf("second replace: %v", err)
	}

	got, err := svc.Select(ctx)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("select returned %d webhooks after upsert, want 1", len(got))
	}
	if got[0].ID != first.ID {
		t.Fatalf("upserted ID = %q, want preserved %q", got[0].ID, first.ID)
	}
	if got[0].URL != "https://example.com/second" {
		t.Fatalf("upserted URL = %q, want refreshed second url", got[0].URL)
	}
	if got[0].Event != "sms:sent" {
		t.Fatalf("upserted Event = %q, want %q", got[0].Event, "sms:sent")
	}
}

// TestSelect_EmptyRegistryReturnsEmptySlice pins AC4: an idle registry yields
// an empty non-nil slice, never nil.
func TestSelect_EmptyRegistryReturnsEmptySlice(t *testing.T) {
	t.Parallel()

	svc, _ := newService(t)

	got, err := svc.Select(context.Background())
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if got == nil {
		t.Fatal("select returned nil, want empty non-nil slice")
	}
	if len(got) != 0 {
		t.Fatalf("select returned %d webhooks, want 0", len(got))
	}
}

// TestSelect_DeviceIDPresent pins owner rule 2 at the Select layer: after a
// Replace that supplied the local device id, Select returns DeviceID present
// (equal to the local id) plus ID/URL/Event from the registry, across three
// distinct events.
//
//nolint:paralleltest,tparallel // subtests accumulate registrations and each asserts len(got) == i+1, so they must run in declaration order
func TestSelect_DeviceIDPresent(t *testing.T) {
	t.Parallel()

	svc, devicesSvc := newService(t)
	ctx := context.Background()
	localID := devicesSvc.Get().ID

	cases := []struct {
		name  string
		url   string
		event smsgateway.WebhookEvent
	}{
		{"sms received", "https://example.com/a", smsgateway.WebhookEventSmsReceived},
		{"sms sent", "http://127.0.0.1:9099/b", "sms:sent"},
		{"mms batch downloaded", "https://example.com/c", smsgateway.WebhookEventMmsBatchDownloaded},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			webhook := newWebhookDTO("", &localID, tc.url, tc.event)
			if err := svc.Replace(ctx, webhook); err != nil {
				t.Fatalf("replace: %v", err)
			}

			got, err := svc.Select(ctx)
			if err != nil {
				t.Fatalf("select: %v", err)
			}
			if len(got) != i+1 {
				t.Fatalf("select returned %d webhooks, want %d", len(got), i+1)
			}

			last := got[len(got)-1]
			if last.DeviceID == nil {
				t.Fatal("DeviceID is nil, want supplied local device id")
			}
			if *last.DeviceID != localID {
				t.Fatalf("DeviceID = %q, want local %q", *last.DeviceID, localID)
			}
			if last.ID != webhook.ID {
				t.Fatalf("ID = %q, want %q", last.ID, webhook.ID)
			}
			if last.URL != tc.url {
				t.Fatalf("URL = %q, want %q", last.URL, tc.url)
			}
			if last.Event != tc.event {
				t.Fatalf("Event = %q, want %q", last.Event, tc.event)
			}
		})
	}
}

// TestSelect_DeviceIDNullWhenUnscoped pins owner rule 1 at the Select layer:
// webhooks registered without a deviceId return DeviceID nil (JSON null), never
// the local device id, across three distinct events.
//
//nolint:paralleltest,tparallel // subtests accumulate registrations and each asserts len(got) == i+1, so they must run in declaration order
func TestSelect_DeviceIDNullWhenUnscoped(t *testing.T) {
	t.Parallel()

	svc, devicesSvc := newService(t)
	ctx := context.Background()
	localID := devicesSvc.Get().ID

	cases := []struct {
		name  string
		url   string
		event smsgateway.WebhookEvent
	}{
		{"sms received", "https://example.com/a", smsgateway.WebhookEventSmsReceived},
		{"sms sent", "http://127.0.0.1:9099/b", "sms:sent"},
		{"system ping", "https://example.com/ping", smsgateway.WebhookEventSystemPing},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			webhook := newWebhookDTO("", nil, tc.url, tc.event)
			if err := svc.Replace(ctx, webhook); err != nil {
				t.Fatalf("replace: %v", err)
			}

			got, err := svc.Select(ctx)
			if err != nil {
				t.Fatalf("select: %v", err)
			}
			if len(got) != i+1 {
				t.Fatalf("select returned %d webhooks, want %d", len(got), i+1)
			}

			last := got[len(got)-1]
			if last.DeviceID != nil {
				t.Fatalf("DeviceID = %q, want nil (registered for all devices; local was %q)", *last.DeviceID, localID)
			}
			if last.ID != webhook.ID {
				t.Fatalf("ID = %q, want %q", last.ID, webhook.ID)
			}
		})
	}
}

// TestDelete_Idempotent pins AC5: deleting an unknown id, an empty id or an
// already-deleted id all succeed without ErrNotFound and without touching
// unrelated rows.
func TestDelete_Idempotent(t *testing.T) {
	t.Parallel()

	svc, _ := newService(t)
	ctx := context.Background()

	kept := newWebhookDTO("w-kept", nil, "https://example.com/kept", "sms:sent")
	if err := svc.Replace(ctx, kept); err != nil {
		t.Fatalf("replace kept: %v", err)
	}
	removed := newWebhookDTO("w-gone", nil, "https://example.com/gone", "sms:failed")
	if err := svc.Replace(ctx, removed); err != nil {
		t.Fatalf("replace removed: %v", err)
	}

	for _, id := range []string{"does-not-exist", "", "w-gone", "w-gone"} {
		if err := svc.Delete(ctx, id); err != nil {
			t.Fatalf("delete %q: %v", id, err)
		}
	}
	if err := svc.Delete(ctx, kept.ID); err != nil {
		t.Fatalf("delete kept: %v", err)
	}
	if err := svc.Delete(ctx, kept.ID); err != nil {
		t.Fatalf("repeat delete kept: %v", err)
	}

	got, err := svc.Select(ctx)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("select after deletes returned %d webhooks, want 0", len(got))
	}
}

// TestSentinels_MatchWithErrorsIs verifies AC6: both sentinels are distinct
// static errors matched only via [errors.Is].
func TestSentinels_MatchWithErrorsIs(t *testing.T) {
	t.Parallel()

	if errors.Is(webhooks.ErrInvalidEvent, webhooks.ErrDeviceNotFound) {
		t.Fatal("ErrInvalidEvent matches ErrDeviceNotFound, want distinct sentinels")
	}
	if errors.Is(webhooks.ErrDeviceNotFound, webhooks.ErrInvalidEvent) {
		t.Fatal("ErrDeviceNotFound matches ErrInvalidEvent, want distinct sentinels")
	}
	if !errors.Is(webhooks.ErrInvalidEvent, webhooks.ErrInvalidEvent) {
		t.Fatal("ErrInvalidEvent does not match itself")
	}
	if !errors.Is(webhooks.ErrDeviceNotFound, webhooks.ErrDeviceNotFound) {
		t.Fatal("ErrDeviceNotFound does not match itself")
	}
}

// TestEmitSmsSent_BuildsOneEnvelopePerMatchingWebhook pins the queue payload shape and
// URL snapshot: only matching registry rows produce queue items, and the
// envelope device id always comes from the local device service.
func TestEmitSmsSent_BuildsOneEnvelopePerMatchingWebhook(t *testing.T) {
	t.Parallel()

	svc, devicesSvc, repo := newServiceFixture(t, webhooks.Config{
		RetryCount: 0,
		SigningKey: testFixtureSigningKey,
		Queue: webhooks.QueueConfig{
			BatchSize:              0,
			RequestTimeout:         0,
			DialTimeout:            0,
			RetryBaseDelay:         0,
			IdleDelay:              0,
			StuckProcessingTimeout: 0,
			CleanupRetention:       0,
		},
	})
	ctx := context.Background()
	localID := devicesSvc.Get().ID

	registered := []struct {
		id  string
		url string
	}{
		{id: "emit-one", url: "https://example.com/one"},
		{id: "emit-two", url: "https://example.com/two"},
	}
	for _, item := range registered {
		webhook := newWebhookDTO(item.id, nil, item.url, "sms:sent")
		if err := svc.Replace(ctx, webhook); err != nil {
			t.Fatalf("replace %s: %v", item.id, err)
		}
	}
	if err := svc.Replace(ctx, newWebhookDTO(
		"emit-mismatch",
		nil,
		"https://example.com/mismatch",
		smsgateway.WebhookEventSmsReceived,
	)); err != nil {
		t.Fatalf("replace mismatch: %v", err)
	}

	at := time.Date(2026, time.September, 25, 12, 0, 0, 0, time.UTC)
	recipient := "+79990009999"
	simNumber := uint8(2)
	svc.EmitMessageSent(webhooks.MessageEvent{
		MessageID:   "message-1",
		PhoneNumber: "+79990001234",
		Sender:      "+79990009999",
		Recipient:   &recipient,
		SimNumber:   &simNumber,
		At:          at,
	})

	items, err := repo.DueItems(ctx, time.Now().Add(time.Hour), 10)
	if err != nil {
		t.Fatalf("read queued items: %v", err)
	}
	if len(items) != len(registered) {
		t.Fatalf("queued items = %d, want %d", len(items), len(registered))
	}

	seen := make(map[string]webhooks.QueueItem, len(items))
	for _, item := range items {
		seen[item.WebhookID] = item
	}
	for _, want := range registered {
		item, ok := seen[want.id]
		if !ok {
			t.Fatalf("queue items = %+v, missing webhook %q", items, want.id)
		}
		if item.URL != want.url {
			t.Errorf("queue URL = %q, want %q", item.URL, want.url)
		}
		if item.Status != webhooks.QueueStatusPending {
			t.Errorf("queue status = %q, want pending", item.Status)
		}
		if item.RetryCount != 0 || item.LastError != nil {
			t.Errorf("queue initial state = %+v, want zero retry/error", item)
		}

		var envelope map[string]any
		unmarshalErr := json.Unmarshal([]byte(item.Payload), &envelope)
		if unmarshalErr != nil {
			t.Fatalf("decode envelope for %s: %v", want.id, unmarshalErr)
		}
		if len(envelope) != 5 {
			t.Errorf("envelope keys = %v, want exactly 5", envelope)
		}
		if id, _ := envelope["id"].(string); id == "" {
			t.Error("envelope id is empty")
		}
		if got, _ := envelope["webhookId"].(string); got != want.id {
			t.Errorf("envelope webhookId = %q, want %q", got, want.id)
		}
		if got, _ := envelope["event"].(string); got != "sms:sent" {
			t.Errorf("envelope event = %q, want %q", got, "sms:sent")
		}
		if got, _ := envelope["deviceId"].(string); got != localID {
			t.Errorf("envelope deviceId = %q, want local device %q", got, localID)
		}
		payload, ok := envelope["payload"].(map[string]any)
		if !ok || payload["phoneNumber"] != "+79990001234" {
			t.Errorf("envelope payload = %#v, want phoneNumber +79990001234", envelope["payload"])
		}
	}
}

func TestMessageEventMethods_MapToEventAndTimestamp(t *testing.T) {
	t.Parallel()

	svc, _, repo := newServiceFixture(t, webhooks.Config{
		RetryCount: 0,
		SigningKey: testFixtureSigningKey,
		Queue: webhooks.QueueConfig{
			BatchSize:              0,
			RequestTimeout:         0,
			DialTimeout:            0,
			RetryBaseDelay:         0,
			IdleDelay:              0,
			StuckProcessingTimeout: 0,
			CleanupRetention:       0,
		},
	})
	ctx := context.Background()
	at := time.Date(2026, time.September, 25, 12, 34, 56, 123456789, time.UTC)
	recipient := "+79990009999"
	simNumber := uint8(2)
	event := webhooks.MessageEvent{
		MessageID:   "message-1",
		PhoneNumber: "+79990001234",
		Sender:      "+79990008888",
		Recipient:   &recipient,
		SimNumber:   &simNumber,
		At:          at,
	}

	tests := []struct {
		name           string
		event          smsgateway.WebhookEvent
		timestampField string
		reason         string
		emit           func(*webhooks.Service, webhooks.MessageEvent)
	}{
		{
			name:           "sent",
			event:          "sms:sent",
			timestampField: "sentAt",
			reason:         "",
			emit: func(svc *webhooks.Service, event webhooks.MessageEvent) {
				svc.EmitMessageSent(event)
			},
		},
		{
			name:           "delivered",
			event:          "sms:delivered",
			timestampField: "deliveredAt",
			reason:         "",
			emit: func(svc *webhooks.Service, event webhooks.MessageEvent) {
				svc.EmitMessageDelivered(event)
			},
		},
		{
			name:           "failed",
			event:          "sms:failed",
			timestampField: "failedAt",
			reason:         "modem unavailable",
			emit: func(svc *webhooks.Service, event webhooks.MessageEvent) {
				svc.EmitMessageFailed(event, "modem unavailable")
			},
		},
		{
			name:           "cancelled",
			event:          "sms:cancelled",
			timestampField: "cancelledAt",
			reason:         "",
			emit: func(svc *webhooks.Service, event webhooks.MessageEvent) {
				svc.EmitMessageCancelled(event)
			},
		},
	}

	for _, tt := range tests {
		id := "event-" + tt.name
		if err := svc.Replace(ctx, newWebhookDTO(
			id,
			nil,
			"https://example.com/"+tt.name,
			tt.event,
		)); err != nil {
			t.Fatalf("replace %s: %v", tt.name, err)
		}
		tt.emit(svc, event)
	}

	items, err := repo.DueItems(ctx, time.Now().Add(time.Hour), len(tests))
	if err != nil {
		t.Fatalf("read queued items: %v", err)
	}
	if len(items) != len(tests) {
		t.Fatalf("queued items = %d, want %d", len(items), len(tests))
	}

	byWebhookID := make(map[string]webhooks.QueueItem, len(items))
	for _, item := range items {
		byWebhookID[item.WebhookID] = item
	}
	for _, tt := range tests {
		item, ok := byWebhookID["event-"+tt.name]
		if !ok {
			t.Fatalf("queue items = %+v, missing webhook %q", items, tt.name)
		}

		var envelope struct {
			Event   smsgateway.WebhookEvent `json:"event"`
			Payload json.RawMessage         `json:"payload"`
		}
		if decodeErr := json.Unmarshal([]byte(item.Payload), &envelope); decodeErr != nil {
			t.Fatalf("decode envelope for %s: %v", tt.name, decodeErr)
		}
		if envelope.Event != tt.event {
			t.Errorf("%s event = %q, want %q", tt.name, envelope.Event, tt.event)
		}

		var payload map[string]json.RawMessage
		if decodeErr := json.Unmarshal(envelope.Payload, &payload); decodeErr != nil {
			t.Fatalf("decode payload for %s: %v", tt.name, decodeErr)
		}
		var fields struct {
			MessageID   string  `json:"messageId"`
			PhoneNumber string  `json:"phoneNumber"`
			Sender      string  `json:"sender"`
			Recipient   *string `json:"recipient"`
			SimNumber   *uint8  `json:"simNumber"`
		}
		if decodeErr := json.Unmarshal(envelope.Payload, &fields); decodeErr != nil {
			t.Fatalf("decode SMS fields for %s: %v", tt.name, decodeErr)
		}
		if fields.MessageID != event.MessageID {
			t.Errorf("%s messageId = %q, want %q", tt.name, fields.MessageID, event.MessageID)
		}
		if fields.PhoneNumber != event.PhoneNumber {
			t.Errorf("%s phoneNumber = %q, want %q", tt.name, fields.PhoneNumber, event.PhoneNumber)
		}
		if fields.Sender != event.Sender {
			t.Errorf("%s sender = %q, want %q", tt.name, fields.Sender, event.Sender)
		}
		if fields.Recipient == nil || *fields.Recipient != *event.Recipient {
			t.Errorf("%s recipient = %v, want %q", tt.name, fields.Recipient, *event.Recipient)
		}
		if fields.SimNumber == nil || *fields.SimNumber != *event.SimNumber {
			t.Errorf("%s simNumber = %v, want %d", tt.name, fields.SimNumber, *event.SimNumber)
		}
		for _, field := range []string{"sentAt", "deliveredAt", "failedAt", "cancelledAt"} {
			if field == tt.timestampField {
				continue
			}
			if _, exists := payload[field]; exists {
				t.Errorf("%s payload contains %q, want only %q", tt.name, field, tt.timestampField)
			}
		}
		rawAt, ok := payload[tt.timestampField]
		if !ok {
			t.Fatalf("%s payload missing %q", tt.name, tt.timestampField)
		}
		var gotAt time.Time
		if decodeErr := json.Unmarshal(rawAt, &gotAt); decodeErr != nil {
			t.Fatalf("decode %s for %s: %v", tt.timestampField, tt.name, decodeErr)
		}
		if !gotAt.Equal(at) {
			t.Errorf("%s = %s, want %s", tt.timestampField, gotAt, at)
		}
		if tt.reason != "" {
			var gotReason string
			if decodeErr := json.Unmarshal(payload["reason"], &gotReason); decodeErr != nil {
				t.Fatalf("decode reason for %s: %v", tt.name, decodeErr)
			}
			if gotReason != tt.reason {
				t.Errorf("reason = %q, want %q", gotReason, tt.reason)
			}
		}
	}
}

// TestMessageEventMethods_EmitLegacyAndNewEventNames pins strategy B at the
// emitter layer: external callers invoke only EmitMessage*, and each method
// emits both its message:* event and the matching legacy sms:* event internally.
// One call queues exactly two envelopes, matched by exact event equality.
func TestMessageEventMethods_EmitLegacyAndNewEventNames(t *testing.T) {
	t.Parallel()

	at := time.Date(2026, time.September, 25, 12, 0, 0, 0, time.UTC)
	event := webhooks.MessageEvent{
		MessageID:   "message-1",
		PhoneNumber: "+79990001234",
		Sender:      "+79990008888",
		At:          at,
	}

	tests := []struct {
		name   string
		legacy smsgateway.WebhookEvent
		modern smsgateway.WebhookEvent
		emit   func(*webhooks.Service, webhooks.MessageEvent)
	}{
		{
			name:   "sent",
			legacy: "sms:sent",
			modern: smsgateway.WebhookEventMessageSent,
			emit:   func(svc *webhooks.Service, e webhooks.MessageEvent) { svc.EmitMessageSent(e) },
		},
		{
			name:   "delivered",
			legacy: "sms:delivered",
			modern: smsgateway.WebhookEventMessageDelivered,
			emit:   func(svc *webhooks.Service, e webhooks.MessageEvent) { svc.EmitMessageDelivered(e) },
		},
		{
			name:   "failed",
			legacy: "sms:failed",
			modern: smsgateway.WebhookEventMessageFailed,
			emit:   func(svc *webhooks.Service, e webhooks.MessageEvent) { svc.EmitMessageFailed(e, "modem unavailable") },
		},
		{
			name:   "cancelled",
			legacy: "sms:cancelled",
			modern: smsgateway.WebhookEventMessageCancelled,
			emit:   func(svc *webhooks.Service, e webhooks.MessageEvent) { svc.EmitMessageCancelled(e) },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			svc, _, repo := newServiceFixture(t, webhooks.Config{
				RetryCount: 0,
				SigningKey: testFixtureSigningKey,
				Queue: webhooks.QueueConfig{
					BatchSize:              0,
					RequestTimeout:         0,
					DialTimeout:            0,
					RetryBaseDelay:         0,
					IdleDelay:              0,
					StuckProcessingTimeout: 0,
					CleanupRetention:       0,
				},
			})
			ctx := context.Background()
			for _, reg := range []struct {
				id    string
				event smsgateway.WebhookEvent
			}{
				{"legacy-" + tt.name, tt.legacy},
				{"message-" + tt.name, tt.modern},
			} {
				if err := svc.Replace(
					ctx,
					newWebhookDTO(reg.id, nil, "https://example.com/"+reg.id, reg.event),
				); err != nil {
					t.Fatalf("replace %s: %v", reg.id, err)
				}
			}

			tt.emit(svc, event)

			items, err := repo.DueItems(ctx, time.Now().Add(time.Hour), 10)
			if err != nil {
				t.Fatalf("read queued items: %v", err)
			}
			if len(items) != 2 {
				t.Fatalf("queued items = %d, want 2", len(items))
			}

			got := map[smsgateway.WebhookEvent]int{}
			payloads := map[smsgateway.WebhookEvent]json.RawMessage{}
			for _, item := range items {
				var envelope struct {
					Event   smsgateway.WebhookEvent `json:"event"`
					Payload json.RawMessage         `json:"payload"`
				}
				if decodeErr := json.Unmarshal([]byte(item.Payload), &envelope); decodeErr != nil {
					t.Fatalf("decode envelope: %v", decodeErr)
				}
				got[envelope.Event]++
				payloads[envelope.Event] = envelope.Payload
			}
			if len(got) != 2 {
				t.Fatalf("emitted events = %v, want legacy %q and new %q", got, tt.legacy, tt.modern)
			}
			for _, want := range []smsgateway.WebhookEvent{tt.legacy, tt.modern} {
				if got[want] != 1 {
					t.Errorf("event %q count = %d, want 1", want, got[want])
				}
			}
			if !bytes.Equal(payloads[tt.legacy], payloads[tt.modern]) {
				t.Errorf(
					"payload bytes differ: legacy=%s, new=%s",
					payloads[tt.legacy],
					payloads[tt.modern],
				)
			}
		})
	}
}

// TestEmitSmsSent_NoMatchesPerformsNoQueueWrites pins the empty-registry and event
// mismatch boundary: emission performs a registry read but creates no queue rows.
func TestEmitSmsSent_NoMatchesPerformsNoQueueWrites(t *testing.T) {
	t.Parallel()

	svc, _, repo := newServiceFixture(t, webhooks.Config{
		RetryCount: 0,
		SigningKey: testFixtureSigningKey,
		Queue: webhooks.QueueConfig{
			BatchSize:              0,
			RequestTimeout:         0,
			DialTimeout:            0,
			RetryBaseDelay:         0,
			IdleDelay:              0,
			StuckProcessingTimeout: 0,
			CleanupRetention:       0,
		},
	})
	ctx := context.Background()

	if err := svc.Replace(ctx, newWebhookDTO(
		"other-event",
		nil,
		"https://example.com/other",
		smsgateway.WebhookEventSmsReceived,
	)); err != nil {
		t.Fatalf("replace webhook: %v", err)
	}

	svc.EmitMessageSent(webhooks.MessageEvent{
		MessageID:   "",
		PhoneNumber: "",
		Sender:      "",
		Recipient:   nil,
		SimNumber:   nil,
		At:          time.Now().UTC(),
	})

	items, err := repo.DueItems(ctx, time.Now().Add(time.Hour), 10)
	if err != nil {
		t.Fatalf("read queued items: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("queued items = %+v, want none", items)
	}
}

// TestEmit_SwallowsPayloadMarshalError pins the fire-and-forget error path:
// an unsupported payload is logged and ignored without creating a queue row.
func TestEmit_SwallowsPayloadMarshalError(t *testing.T) {
	t.Parallel()

	svc, _, repo := newServiceFixture(t, webhooks.Config{
		RetryCount: 0,
		SigningKey: testFixtureSigningKey,
		Queue: webhooks.QueueConfig{
			BatchSize:              0,
			RequestTimeout:         0,
			DialTimeout:            0,
			RetryBaseDelay:         0,
			IdleDelay:              0,
			StuckProcessingTimeout: 0,
			CleanupRetention:       0,
		},
	})
	ctx := context.Background()

	if err := svc.Replace(ctx, newWebhookDTO(
		"marshal-error",
		nil,
		"https://example.com/hook",
		"sms:sent",
	)); err != nil {
		t.Fatalf("replace webhook: %v", err)
	}

	svc.EmitForTest("sms:sent", func() {})

	items, err := repo.DueItems(ctx, time.Now().Add(time.Hour), 10)
	if err != nil {
		t.Fatalf("read queued items: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("queued items = %+v, want none after marshal error", items)
	}
}

// TestMetrics_Mutators pins that each public mutator increments its own counter.
func TestMetrics_Mutators(t *testing.T) {
	t.Parallel()

	metrics := newTestMetrics()
	metrics.IncEnqueued()
	metrics.IncDelivered()
	metrics.IncFailed()
	metrics.IncPermanentlyFailed()

	tests := []struct {
		name string
		want float64
	}{
		{"at_gateway_webhooks_enqueued_total", 1},
		{"at_gateway_webhooks_delivered_total", 1},
		{"at_gateway_webhooks_failed_total", 1},
		{"at_gateway_webhooks_permanently_failed_total", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := webhooks.CounterValue(metrics, tt.name); got != tt.want {
				t.Fatalf("counter value = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestReplace_AcceptsBothLegacyAndMessageEventNames pins T5 AC1: registration
// validation accepts every legacy sms:* AND message:* name through the
// client-go event list (exact membership, no alias matching), persists one
// row per name, and echoes a generated id. Unknown-name rejection stays
// covered by TestReplace_InvalidEvent.
func TestReplace_AcceptsBothLegacyAndMessageEventNames(t *testing.T) {
	t.Parallel()

	svc, _ := newService(t)
	ctx := context.Background()

	names := []smsgateway.WebhookEvent{
		"sms:sent",
		"sms:delivered",
		"sms:failed",
		"sms:cancelled",
		"message:sent",
		"message:delivered",
		"message:failed",
		"message:cancelled",
	}
	for _, name := range names {
		if !smsgateway.IsValidWebhookEvent(name) {
			t.Errorf("IsValidWebhookEvent(%q) = false, want true (validation accepts both families)", name)
		}

		webhook := newWebhookDTO("", nil, "https://example.com/"+name, name)
		if err := svc.Replace(ctx, webhook); err != nil {
			t.Fatalf("replace %q: %v", name, err)
		}
		if webhook.ID == "" {
			t.Fatalf("replace %q did not generate an id", name)
		}
	}

	got, err := svc.Select(ctx)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(got) != len(names) {
		t.Fatalf("registry rows = %d, want %d (both families persisted)", len(got), len(names))
	}
	seen := make(map[smsgateway.WebhookEvent]int, len(got))
	for _, row := range got {
		seen[row.Event]++
	}
	for _, name := range names {
		if seen[name] != 1 {
			t.Errorf("registry rows for %q = %d, want exactly 1 with the exact name", name, seen[name])
		}
	}
}

// TestEmit_ResolvesBothNameFamiliesByExactEquality pins T5 registration/lookup
// behavior: both families register side by side, one dual emission serves each
// row exactly its own family's envelope, single-name emissions resolve only
// the exact matching row (no alias bridging), and the legacy registry row's
// stored event string is never rewritten by message:* activity.
func TestEmit_ResolvesBothNameFamiliesByExactEquality(t *testing.T) {
	t.Parallel()

	svc, _, repo := newServiceFixture(t, webhooks.Config{
		RetryCount: 0,
		SigningKey: testFixtureSigningKey,
		Queue: webhooks.QueueConfig{
			BatchSize:              0,
			RequestTimeout:         0,
			DialTimeout:            0,
			RetryBaseDelay:         0,
			IdleDelay:              0,
			StuckProcessingTimeout: 0,
			CleanupRetention:       0,
		},
	})
	ctx := context.Background()

	registrations := []struct {
		id    string
		event smsgateway.WebhookEvent
	}{
		{"legacy-row", "sms:sent"},
		{"message-row", smsgateway.WebhookEventMessageSent},
		{"unrelated-row", smsgateway.WebhookEventSmsReceived},
	}
	for _, reg := range registrations {
		if err := svc.Replace(
			ctx,
			newWebhookDTO(reg.id, nil, "https://example.com/"+reg.id, reg.event),
		); err != nil {
			t.Fatalf("replace %s (%q): %v", reg.id, reg.event, err)
		}
	}

	// queuedEventCounts reads every due queue item and counts decoded envelope
	// events per webhook id: (webhook id -> event name -> occurrences).
	queuedEventCounts := func(t *testing.T) map[string]map[smsgateway.WebhookEvent]int {
		t.Helper()

		items, err := repo.DueItems(context.Background(), time.Now().Add(time.Hour), 32)
		if err != nil {
			t.Fatalf("read queued items: %v", err)
		}
		counts := make(map[string]map[smsgateway.WebhookEvent]int, len(items))
		for _, item := range items {
			var envelope struct {
				Event smsgateway.WebhookEvent `json:"event"`
			}
			if decodeErr := json.Unmarshal([]byte(item.Payload), &envelope); decodeErr != nil {
				t.Fatalf("decode envelope for webhook %s: %v", item.WebhookID, decodeErr)
			}
			if counts[item.WebhookID] == nil {
				counts[item.WebhookID] = map[smsgateway.WebhookEvent]int{}
			}
			counts[item.WebhookID][envelope.Event]++
		}
		return counts
	}
	assertCounts := func(stage string, want map[string]map[smsgateway.WebhookEvent]int) {
		t.Helper()

		got := queuedEventCounts(t)
		if len(got) != len(want) {
			t.Fatalf("%s: queued webhooks = %v, want %v", stage, got, want)
		}
		for id, wantEvents := range want {
			gotEvents, ok := got[id]
			if !ok {
				t.Fatalf("%s: queued webhooks = %v, missing %s", stage, got, id)
			}
			if len(gotEvents) != len(wantEvents) {
				t.Fatalf("%s: events for %s = %v, want %v", stage, id, gotEvents, wantEvents)
			}
			for event, wantCount := range wantEvents {
				if gotEvents[event] != wantCount {
					t.Errorf(
						"%s: count for %s/%q = %d, want %d",
						stage, id, event, gotEvents[event], wantCount,
					)
				}
			}
		}
	}

	// Dual emission serves each family exactly once, to its own row.
	svc.EmitMessageSent(webhooks.MessageEvent{
		MessageID: "m-dual",
		At:        time.Now().UTC(),
	})
	assertCounts("after dual emission", map[string]map[smsgateway.WebhookEvent]int{
		"legacy-row":  {"sms:sent": 1},
		"message-row": {smsgateway.WebhookEventMessageSent: 1},
	})

	// Exact-equality lookups: a legacy-only emission resolves only the legacy
	// row; a message-only emission resolves only the message row.
	svc.EmitForTest("sms:sent", webhooks.MessageEvent{MessageID: "m-legacy", At: time.Now().UTC()})
	assertCounts("after legacy-only emission", map[string]map[smsgateway.WebhookEvent]int{
		"legacy-row":  {"sms:sent": 2},
		"message-row": {smsgateway.WebhookEventMessageSent: 1},
	})

	svc.EmitForTest("message:sent", webhooks.MessageEvent{MessageID: "m-message", At: time.Now().UTC()})
	assertCounts("after message-only emission", map[string]map[smsgateway.WebhookEvent]int{
		"legacy-row":  {"sms:sent": 2},
		"message-row": {smsgateway.WebhookEventMessageSent: 2},
	})

	// Registry rows stay byte-untouched: exact original event strings.
	got, err := svc.Select(ctx)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(got) != len(registrations) {
		t.Fatalf("registry rows after emission = %d, want %d", len(got), len(registrations))
	}
	for _, reg := range registrations {
		found := false
		for _, row := range got {
			if row.ID != reg.id {
				continue
			}
			found = true
			if row.Event != reg.event {
				t.Errorf(
					"registry row %s event = %q, want untouched %q",
					reg.id, row.Event, reg.event,
				)
			}
		}
		if !found {
			t.Errorf("registry row %s missing after emission", reg.id)
		}
	}
}

// legacyQueuedEnvelope is a pre-upgrade queue payload: a legacy sms:sent
// envelope stored before message:* existed. Delivery must POST these exact
// bytes and sign them as-is - no rewrite, no event rename, no re-marshal.
const legacyQueuedEnvelope = `{"id":"legacy-env-1","webhookId":"legacy-registry-row","event":"sms:sent","deviceId":"PyDmBQZZXYmyxMwED8Fzy","payload":{"messageId":"msg-legacy-1","phoneNumber":"+79990001234","sender":"+79990009999","sentAt":"2026-09-25T12:00:00Z"}}`

// persistedLegacySigningKey is seeded through the settings row so the worker
// resolves the PERSISTED key (stored beats configured) and the test proves the
// signature verifies against that key specifically, not the config default.
const persistedLegacySigningKey = "legacy-persisted-key"

// TestRun_LegacyQueuedEnvelopeDeliversWithUnmodifiedSignature is the T5
// backward-compat proof: a legacy sms:sent envelope seeded before this task
// delivers byte-identical, keeps its legacy event name, and carries an
// X-Signature that independently verifies as HMAC-SHA256 over the raw stored
// bytes with the persisted signing key - no payload rewrite and no signature
// recompute anywhere in the path.
func TestRun_LegacyQueuedEnvelopeDeliversWithUnmodifiedSignature(t *testing.T) {
	t.Parallel()

	log := &requestLog{
		mu:       sync.Mutex{},
		requests: []capturedRequest{},
	}
	server := newRequestServer(t, log, func(int) int { return http.StatusOK }, nil)
	fixture := newRunFixture(t, runConfig(1))

	if err := settings.NewRepository(fixture.db).
		Set(context.Background(), "webhooks.signing_key", persistedLegacySigningKey); err != nil {
		t.Fatalf("seed persisted signing key: %v", err)
	}

	now := time.Now().UTC()
	legacyItem := newQueueItem(
		"legacy-delivery",
		"legacy-registry-row",
		server.URL,
		legacyQueuedEnvelope,
		now.Add(-time.Hour),
		now.Add(-time.Hour),
	)
	if err := fixture.repo.Enqueue(context.Background(), legacyItem); err != nil {
		t.Fatalf("enqueue legacy envelope: %v", err)
	}

	worker := startWorker(t, fixture.service)
	waitForStatus(t, fixture, "legacy-delivery", webhooks.QueueStatusCompleted)
	worker.stop(t)

	requests := log.snapshot()
	if len(requests) != 1 {
		t.Fatalf("POST count = %d, want 1", len(requests))
	}
	delivered := requests[0]

	// 1. Delivered bytes are the seeded legacy bytes, byte-for-byte.
	if string(delivered.body) != legacyQueuedEnvelope {
		t.Errorf(
			"delivered body = %q, want byte-identical seeded envelope %q",
			delivered.body, legacyQueuedEnvelope,
		)
	}

	// 2. The stored queue row is untouched after delivery (no rewrite).
	stored := loadQueueItem(t, fixture.db, "legacy-delivery")
	if stored.Payload != legacyQueuedEnvelope {
		t.Errorf(
			"stored payload after delivery = %q, want unmodified %q",
			stored.Payload, legacyQueuedEnvelope,
		)
	}

	// 3. The legacy event name survives delivery - never renamed to message:*.
	var envelope struct {
		Event smsgateway.WebhookEvent `json:"event"`
	}
	if decodeErr := json.Unmarshal(delivered.body, &envelope); decodeErr != nil {
		t.Fatalf("decode delivered envelope: %v", decodeErr)
	}
	if envelope.Event != "sms:sent" {
		t.Errorf("delivered event = %q, want legacy %q", envelope.Event, "sms:sent")
	}

	// 4. X-Signature verifies against the PERSISTED key over the raw bytes.
	if delivered.timestamp == "" {
		t.Fatal("delivered request has no X-Timestamp")
	}
	wantSignature := hmacSHA256Hex(persistedLegacySigningKey, delivered.body, delivered.timestamp)
	if delivered.signature != wantSignature {
		t.Errorf(
			"X-Signature = %q, want %q (HMAC-SHA256 over raw stored bytes with persisted key)",
			delivered.signature, wantSignature,
		)
	}
	// The configured key must NOT have produced this signature: the persisted
	// settings-row key took precedence.
	configuredSignature := hmacSHA256Hex(testSigningKey, delivered.body, delivered.timestamp)
	if delivered.signature == configuredSignature {
		t.Errorf(
			"X-Signature matches the configured key signature %q, want the persisted key to win",
			configuredSignature,
		)
	}
}

// hmacSHA256Hex recomputes the wire signature independently of the production
// signer: bare lowercase hex HMAC-SHA256 over body concatenated with the
// unix-seconds timestamp.
func hmacSHA256Hex(key string, body []byte, timestamp string) string {
	mac := hmac.New(sha256.New, []byte(key))
	_, _ = mac.Write(body)
	_, _ = mac.Write([]byte(timestamp))
	return hex.EncodeToString(mac.Sum(nil))
}
