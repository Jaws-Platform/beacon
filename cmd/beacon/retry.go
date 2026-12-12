package main

import (
	"fmt"
	"io"

	"github.com/Jaws-Platform/beacon/internal/canonical"
	"github.com/Jaws-Platform/beacon/internal/promotion"
)

// retryID is the owner's tool for signing a retry after manual recovery. It
// reads {"approval": {...}, "retry": {...}} and prints the approval_id the
// new payload must carry before it is signed. Nothing is stored or sent.
func retryID(stdin io.Reader, stdout, stderr io.Writer) int {
	input, err := io.ReadAll(io.LimitReader(stdin, 1<<16))
	if err == nil {
		var decoded any
		if decoded, err = canonical.Decode(input); err == nil {
			document, _ := decoded.(map[string]any)
			approval, isApproval := document["approval"].(map[string]any)
			retry, isRetry := document["retry"].(map[string]any)
			if len(document) == 2 && isApproval && isRetry {
				var id string
				if id, err = promotion.RetryID(approval, retry); err == nil {
					fmt.Fprintln(stdout, id)
					return 0
				}
			}
		}
	}
	fmt.Fprintln(stderr, `retry-id reads one JSON object with "approval" and "retry" objects from standard input`)
	return 2
}
