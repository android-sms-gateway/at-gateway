package webhooks

import (
	"time"

	"github.com/android-sms-gateway/client-go/smsgateway"
)

// MessageEvent is the shared base input for message-related webhook events:
// SMS today, MMS later. Per-event MMS fields are added by future MMS methods,
// not here.
type MessageEvent struct {
	MessageID   string
	PhoneNumber string
	Sender      string
	Recipient   *string
	SimNumber   *uint8
	At          time.Time
}

// EmitMessageSent emits message:sent and its deprecated sms:sent counterpart
// (strategy B) from ONE payload value, legacy first. At is serialized as
// sentAt. The legacy name is a literal because client-go marks its
// WebhookEventSms* constants deprecated.
func (s *Service) EmitMessageSent(e MessageEvent) {
	payload := smsgateway.SmsSentPayload{
		SmsEventPayload: smsgateway.SmsEventPayload{
			MessageID:   e.MessageID,
			PhoneNumber: e.PhoneNumber,
			Sender:      e.Sender,
			Recipient:   e.Recipient,
			SimNumber:   e.SimNumber,
		},
		SentAt: e.At,
	}

	s.emit("sms:sent", payload)
	s.emit(smsgateway.WebhookEventMessageSent, payload)
}

// EmitMessageDelivered emits message:delivered and its deprecated sms:delivered
// counterpart (strategy B) from ONE payload value, legacy first. At is
// serialized as deliveredAt.
func (s *Service) EmitMessageDelivered(e MessageEvent) {
	payload := smsgateway.SmsDeliveredPayload{
		SmsEventPayload: smsgateway.SmsEventPayload{
			MessageID:   e.MessageID,
			PhoneNumber: e.PhoneNumber,
			Sender:      e.Sender,
			Recipient:   e.Recipient,
			SimNumber:   e.SimNumber,
		},
		DeliveredAt: e.At,
	}

	s.emit("sms:delivered", payload)
	s.emit(smsgateway.WebhookEventMessageDelivered, payload)
}

// EmitMessageFailed emits message:failed and its deprecated sms:failed
// counterpart (strategy B) from ONE payload value, legacy first. At is
// serialized as failedAt.
func (s *Service) EmitMessageFailed(e MessageEvent, reason string) {
	payload := smsgateway.SmsFailedPayload{
		SmsEventPayload: smsgateway.SmsEventPayload{
			MessageID:   e.MessageID,
			PhoneNumber: e.PhoneNumber,
			Sender:      e.Sender,
			Recipient:   e.Recipient,
			SimNumber:   e.SimNumber,
		},
		FailedAt: e.At,
		Reason:   reason,
	}

	s.emit("sms:failed", payload)
	s.emit(smsgateway.WebhookEventMessageFailed, payload)
}

// EmitMessageCancelled emits message:cancelled and its deprecated sms:cancelled
// counterpart (strategy B) from ONE payload value, legacy first. At is
// serialized as cancelledAt.
func (s *Service) EmitMessageCancelled(e MessageEvent) {
	payload := smsgateway.SmsCancelledPayload{
		SmsEventPayload: smsgateway.SmsEventPayload{
			MessageID:   e.MessageID,
			PhoneNumber: e.PhoneNumber,
			Sender:      e.Sender,
			Recipient:   e.Recipient,
			SimNumber:   e.SimNumber,
		},
		CancelledAt: e.At,
	}

	s.emit("sms:cancelled", payload)
	s.emit(smsgateway.WebhookEventMessageCancelled, payload)
}
