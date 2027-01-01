// mongodb_exporter
// Copyright (C) 2025 Percona LLC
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

package mongouri

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name, uri, host, user, query string
	}{
		{name: "host and port", uri: "mongodb://127.0.0.1:27017/admin", host: "127.0.0.1:27017"},
		{name: "IPv6", uri: "mongodb://[::1]:27017", host: "[::1]:27017"},
		{name: "socket", uri: "mongodb://%2Ftmp%2Fmongodb-27017.sock", host: "%2Ftmp%2Fmongodb-27017.sock"},
		{
			name:  "socket with credentials and options",
			uri:   "mongodb://usr:p%40ss@%2Ftmp%2Fmongodb-27017.sock/?directConnection=true",
			host:  "%2Ftmp%2Fmongodb-27017.sock",
			user:  "usr:p%40ss",
			query: "directConnection=true",
		},
		{
			name: "two sockets",
			uri:  "mongodb://%2Ftmp%2Fa.sock,%2Ftmp%2Fb.sock/",
			host: "%2Ftmp%2Fa.sock,%2Ftmp%2Fb.sock",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			parsed, err := Parse(tt.uri)
			require.NoError(t, err)
			assert.Equal(t, tt.host, parsed.Host)
			assert.Equal(t, tt.user, parsed.User.String())
			assert.Equal(t, tt.query, parsed.RawQuery)
		})
	}

	for _, uri := range []string{
		"mongodb://usr:p%zz@127.0.0.1", "mongodb://127.0.0.1:port", "%",
		"mongodb://host%zz", "mongodb://ho%73t", "mongodb://%2Ftmp%2Fa.sock,host%zz",
	} {
		_, err := Parse(uri)
		require.Error(t, err, uri)
	}
}

func TestIsSocket(t *testing.T) {
	t.Parallel()

	assert.True(t, IsSocket("%2Ftmp%2Fa.sock"))
	assert.True(t, IsSocket("%2ftmp%2fa.sock"))
	for _, host := range []string{"", "127.0.0.1", "[fe80::1%25eth0]", "host%zz", "%2Ftmp%zz"} {
		assert.False(t, IsSocket(host), host)
	}
}
