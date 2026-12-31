package notify

import (
	"errors"
	"net/url"
)

// withoutURL drops the request URL net/http puts into its errors. A Telegram
// URL carries the bot token and a chat webhook URL is itself a credential, and
// these errors are logged.
func withoutURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}
