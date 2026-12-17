/*
Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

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

package majorupgradeadapter

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
)

const scramSHA256 = "scram-sha-256"

// upgradePasswordLiteral builds the PostgreSQL SCRAM verifier (RFC 5802/7677)
// before SQL is sent. Attempt passwords are generated as base64url ASCII;
// reject other input rather than apply a different Unicode normalization.
func upgradePasswordLiteral(password string) (string, error) {
	if password == "" {
		return "", errors.New("upgrade password is empty")
	}
	for _, r := range password {
		if r < 0x20 || r > 0x7e {
			return "", errors.New("upgrade password must be printable ASCII")
		}
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generating upgrade password salt: %w", err)
	}
	return upgradePasswordLiteralFromSalt(password, salt)
}

func upgradePasswordLiteralFromSalt(password string, salt []byte) (string, error) {
	salted, err := pbkdf2.Key(sha256.New, password, salt, 4096, sha256.Size)
	if err != nil {
		return "", errors.New("deriving upgrade password verifier failed")
	}
	key := func(label string) []byte {
		mac := hmac.New(sha256.New, salted)
		mac.Write([]byte(label))
		return mac.Sum(nil)
	}
	stored := sha256.Sum256(key("Client Key"))
	encode := base64.StdEncoding.EncodeToString
	return quoteSQLStringLiteral(fmt.Sprintf("SCRAM-SHA-256$4096:%s$%s:%s", encode(salt), encode(stored[:]), encode(key("Server Key")))), nil
}
