// Copyright 2026 National Library of Norway.
// SPDX-License-Identifier: Apache-2.0

package cmd

import (
	"crypto/sha1"
	"encoding/base32"
	"fmt"
)

func syntheticLabel(data string) string {
	sum := sha1.Sum([]byte(data))
	return "sha1:" + base32.StdEncoding.EncodeToString(sum[:])
}

func syntheticChunked(version string, id int, entity string) (string, string) {
	body := fmt.Sprintf("%x\r\n%s\r\n0\r\n\r\n", len(entity), entity)
	http := "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n" + body
	return fmt.Sprintf("WARC/%s\r\nWARC-Type: response\r\nWARC-Record-ID: <urn:uuid:20add669-b781-4c66-977c-%012d>\r\nWARC-Date: 2022-01-01T00:00:00Z\r\nWARC-Target-URI: https://example.org/%d\r\nContent-Type: application/http; msgtype=response\r\nWARC-Payload-Digest: %s\r\nContent-Length: %d\r\n\r\n%s\r\n\r\n", version, id, id, syntheticLabel(body), len(http), http), http
}
