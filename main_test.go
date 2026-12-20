// Copyright 2026 SplatterVault
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"context"
	"testing"

	"github.com/heroiclabs/nakama-common/runtime"
)

type sentNotification struct {
	userID, subject string
	code            int
	persistent      bool
}

// notifyNK records NotificationSend calls.
type notifyNK struct {
	runtime.NakamaModule
	sent []sentNotification
}

func (n *notifyNK) NotificationSend(_ context.Context, userID, subject string, _ map[string]any, code int, _ string, persistent bool) error {
	n.sent = append(n.sent, sentNotification{userID, subject, code, persistent})
	return nil
}

type quietLogger struct{ runtime.Logger }

func TestNotifyIsPersistent(t *testing.T) {
	nk := &notifyNK{}
	notify(context.Background(), quietLogger{}, nk, []string{"a", "b"}, NotificationServerReady, map[string]any{"port": 7777})
	if len(nk.sent) != 2 {
		t.Fatalf("sent %+v", nk.sent)
	}
	for _, n := range nk.sent {
		// A player who reconnects while the server starts must still get the address.
		if !n.persistent || n.subject != notificationSubject || n.code != NotificationServerReady {
			t.Fatalf("notification %+v", n)
		}
	}
}
