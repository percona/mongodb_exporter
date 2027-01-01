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

// Package mongouri parses MongoDB connection strings.
package mongouri

import (
	"net/url"
	"strings"
)

// Parse parses a MongoDB URI like url.Parse, and also accepts a percent-encoded path to a UNIX
// domain socket as the host, which url.Parse rejects. Such a host is returned as it is written,
// for example "%2Ftmp%2Fmongodb-27017.sock".
func Parse(uri string) (*url.URL, error) {
	parsed, err := url.Parse(uri)
	if err == nil {
		return parsed, nil
	}

	scheme, rest, ok := strings.Cut(uri, "://")
	if !ok {
		return nil, err //nolint:wrapcheck
	}

	end := len(rest)
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		end = i
	}
	start := strings.LastIndex(rest[:end], "@") + 1

	for _, host := range strings.Split(rest[start:end], ",") {
		if strings.Contains(host, "%") && !IsSocket(host) {
			return nil, err //nolint:wrapcheck
		}
	}

	// "%25" is the only escape url.Parse accepts in a host, and it decodes to "%".
	host := strings.ReplaceAll(rest[start:end], "%", "%25")
	if fixed, fixedErr := url.Parse(scheme + "://" + rest[:start] + host + rest[end:]); fixedErr == nil {
		return fixed, nil
	}

	return nil, err //nolint:wrapcheck
}

// IsSocket reports whether the host of a URI is a percent-encoded path to a UNIX domain socket.
func IsSocket(host string) bool {
	path, err := url.PathUnescape(host)

	return err == nil && path != host && strings.HasPrefix(path, "/")
}
