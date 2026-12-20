package command

import "github.com/MIERAI/api-factory/runtime/secret"

func secretSign(name string, parts ...string) string {
	return secret.SignWith(secret.TestKey(name), parts...)
}
