//go:build test_all || test_functional || test_unit

/*
Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

import (
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Preserve the parse error's reason without logging connection settings.
func redactPostgreSQLTestParseError(err error) error {
	if err == nil {
		return nil
	}
	parseErr, ok := errors.AsType[*pgconn.ParseConfigError](err)
	if !ok {
		return errors.New("invalid PostgreSQL connection settings")
	}
	redacted := *parseErr
	redacted.ConnString = "<redacted>"
	message := redacted.Error()
	if cause := redacted.Unwrap(); cause != nil {
		reason, found := strings.CutSuffix(message, " ("+cause.Error()+")")
		if !found {
			return errors.New("invalid PostgreSQL connection settings")
		}
		message = reason
	}
	return errors.New(message)
}
