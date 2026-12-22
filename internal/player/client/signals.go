package client

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

type Signal struct {
	ChoiceRevision int64           `json:"-"`
	ID             string          `json:"id"`
	Generation     int64           `json:"generation"`
	Type           string          `json:"type"`
	Payload        json.RawMessage `json:"payload"`
	ExpiresAt      time.Time       `json:"expiresAt"`
}

type SignalAck struct {
	ID     string          `json:"id"`
	Result string          `json:"result"`
	Status json.RawMessage `json:"status,omitempty"`
}

type SignalExchange struct {
	Generation int64           `json:"generation"`
	State      json.RawMessage `json:"state,omitempty"`
	Seq        int64           `json:"seq,omitempty"`
	CausedBy   string          `json:"causedBy,omitempty"`
	Ack        *SignalAck      `json:"ack,omitempty"`
}

type SignalPage struct {
	ChoiceRevision int64   `json:"choiceRevision,omitempty"`
	Generation     int64   `json:"generation"`
	Signal         *Signal `json:"signal"`
}

// ExchangeSignals publishes the current state and acknowledgement before the
// default ten-second wait. The renderer, not the HTTP client, owns redelivery.
func (c *Client) ExchangeSignals(ctx context.Context, exchange SignalExchange) (SignalPage, error) {
	var page SignalPage
	err := c.jsonOperation(ctx, http.MethodPost, "/player/signals:exchange", nil, exchange, "", []int{http.StatusOK}, &page, 10*time.Second)
	return page, err
}
