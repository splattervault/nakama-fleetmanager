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

package splattervault

import (
	"fmt"

	"github.com/heroiclabs/nakama-common/runtime"
)

// redactingLogger removes the API key from every message and field before it reaches Nakama's logger. Nothing in
// the fleet manager logs the key; this is a second line of defence against text that came back from outside.
type redactingLogger struct {
	inner  runtime.Logger
	secret string
}

func (l *redactingLogger) clean(format string, v []any) string {
	return redactSecret(fmt.Sprintf(format, v...), l.secret)
}

func (l *redactingLogger) Debug(format string, v ...any) { l.inner.Debug("%s", l.clean(format, v)) }
func (l *redactingLogger) Info(format string, v ...any)  { l.inner.Info("%s", l.clean(format, v)) }
func (l *redactingLogger) Warn(format string, v ...any)  { l.inner.Warn("%s", l.clean(format, v)) }
func (l *redactingLogger) Error(format string, v ...any) { l.inner.Error("%s", l.clean(format, v)) }

func (l *redactingLogger) WithField(key string, v any) runtime.Logger {
	return &redactingLogger{inner: l.inner.WithField(key, l.cleanValue(v)), secret: l.secret}
}

func (l *redactingLogger) WithFields(fields map[string]any) runtime.Logger {
	cleaned := make(map[string]any, len(fields))
	for k, v := range fields {
		cleaned[k] = l.cleanValue(v)
	}
	return &redactingLogger{inner: l.inner.WithFields(cleaned), secret: l.secret}
}

func (l *redactingLogger) Fields() map[string]any { return l.inner.Fields() }

func (l *redactingLogger) cleanValue(v any) any {
	switch t := v.(type) {
	case string:
		return redactSecret(t, l.secret)
	case error:
		return redactSecret(t.Error(), l.secret)
	case fmt.Stringer:
		return redactSecret(t.String(), l.secret)
	default:
		return v
	}
}
