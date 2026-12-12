package database

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// TestProduceRequestedEventWithoutAProducer: a build or configuration with no notification producer (a Community
// Edition without a mail sender) refuses a requested event with ErrRequestedEventNoProducer, so the route answers
// "not sent" at once. It must never reach a nil producer. Shared by both editions, so it carries no build tag.
func TestProduceRequestedEventWithoutAProducer(t *testing.T) {
	c := &Client{}
	site := "22222222-2222-4222-8222-222222222222"
	person := messaging.Subject{SubjectType: messaging.SubjectTypeUser, SubjectRef: "11111111-1111-4111-8111-111111111111"}
	_, err := c.ProduceRequestedEvent(context.Background(), "33333333-3333-4333-8333-333333333333",
		notifications.IdentitySetupLink, json.RawMessage(`{"domain":"example.com"}`), "https://pulse.example/sites/"+site,
		messaging.ProduceOpts{SiteID: &site, Recipients: []messaging.Subject{person}})
	if !errors.Is(err, ErrRequestedEventNoProducer) {
		t.Fatalf("without a producer: err %v; want ErrRequestedEventNoProducer", err)
	}
}
