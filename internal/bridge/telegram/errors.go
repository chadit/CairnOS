package telegram

import "errors"

var (
	// errBotAPI marks a Bot API call that failed. The message carries the method
	// name and a token-redacted cause, never the raw transport error, because
	// net/http's *url.Error holds the full URL and the token rides in its path.
	errBotAPI = errors.New("telegram bot api call failed")

	// errBadCallback marks a callback query whose callback_data does not parse
	// into a known confirm routing key.
	errBadCallback = errors.New("telegram callback data names no confirm route")
)
