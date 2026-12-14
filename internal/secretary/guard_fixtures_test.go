package secretary_test

import (
	"fmt"
	"math/rand"
	"strings"
)

// Fictional fixtures only (AGENTS.md shared tools): public card test numbers,
// values built here from a fixed seed, and made-up words. None is a real key,
// number or account.

const (
	alnum  = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	hexAlf = "0123456789abcdef"
)

// seeded makes n characters from alphabet with a fixed seed.
func seeded(seed int64, n int, alphabet string) string {
	r := rand.New(rand.NewSource(seed))
	b := make([]byte, n)
	for i := range b {
		b[i] = alphabet[r.Intn(len(alphabet))]
	}
	return string(b)
}

// mixedRun is a run with a letter and a digit and high entropy, from a seed.
func mixedRun(seed int64, n int) string {
	for s := seed; ; s += 1000 {
		run := seeded(s, n, alnum)
		if strings.ContainsAny(run, "0123456789") && strings.ContainsAny(run, "abcdefghijklmnopqrstuvwxyz") && strings.ContainsAny(run, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") {
			return run
		}
	}
}

func uuidFrom(seed int64) string {
	h := seeded(seed, 32, hexAlf)
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// luhnWith appends the Luhn check digit to prefix.
func luhnWith(prefix string) string {
	for d := 0; d < 10; d++ {
		cand := prefix + fmt.Sprint(d)
		sum, dbl := 0, false
		for i := len(cand) - 1; i >= 0; i-- {
			n := int(cand[i] - '0')
			if dbl {
				if n *= 2; n > 9 {
					n -= 9
				}
			}
			sum += n
			dbl = !dbl
		}
		if sum%10 == 0 {
			return cand
		}
	}
	panic("unreachable")
}

// breakLuhn changes the last digit so a Luhn-valid number fails the check.
func breakLuhn(valid string) string {
	last := valid[len(valid)-1]
	next := byte('0' + (last-'0'+1)%10)
	return valid[:len(valid)-1] + string(next)
}

type kindFixtures struct{ Hits, Near []string }

// ibanFictional is the textbook example IBAN used in documentation.
const ibanFictional = "GB82 WEST 1234 5698 7654 32"

// fixtures has, for each kind, at least 3 texts that hit and 3 near-misses.
// Every Hits[0] is a short text that hits on its own and holds no character a
// JSON encoder escapes, so tests can plant it in a title and look for it in the
// encoded result.
func fixtures() map[string]kindFixtures {
	sin := luhnWith("12345678")
	sinFmt := sin[:3] + "-" + sin[3:6] + "-" + sin[6:]
	sinSp := sin[:3] + " " + sin[3:6] + " " + sin[6:]
	return map[string]kindFixtures{
		"licence_key": {
			Hits: []string{"ABCD1-EFGH2-JKLM3-NPQR4", "Your licence key: AB12CD34EF", "serial number 9A8B7C6D5E", "Activation code: Z9Y8X7W6V5U4", "XXXX1-YYYY2-ZZZZ3-WWWW4-VVVV5-UUUU6"},
			Near: []string{"order ORD-2026-0042", "licence key renewal letter", "serial number unknown", "ABCDE-FGHIJ-KLMNO-PQRST", "2026-1214-0930-1200", "product key features"},
		},
		"api_token": {
			Hits: []string{"sk_test_" + mixedRun(11, 24), "ghp_" + mixedRun(12, 36), "AK"+"IA"+seeded(21, 16, "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"), "AIza" + mixedRun(13, 35), "xoxb-1234567890-" + mixedRun(14, 12),
				"ey"+"J"+seeded(22, 12, alnum)+".ey"+"J"+seeded(23, 12, alnum)+"."+seeded(24, 12, alnum), "sk-" + mixedRun(15, 30), mixedRun(16, 40)},
			Near: []string{"task-" + seeded(1, 24, "0123456789"), "ask-me-anything-about-gardening", "skip-this-step-please-now", "sk-short", "key id 123", "my_ghp_notes are fine"},
		},
		"private_key": {
			Hits: []string{"-----BEGIN PRIVATE KEY-----", "-----BEGIN OPENSSH PRIVATE KEY-----", "-----BEGIN PGP PRIVATE KEY BLOCK-----", "-----BEGIN CERTIFICATE-----"},
			Near: []string{"BEGIN the meeting", "begin private key notes", "-----END PRIVATE KEY-----", "---BEGIN---"},
		},
		"password": {
			Hits: []string{"Your password is Blue-Kettle-42", "pwd: hunter2abc", "PIN: 4821", "passcode is 9XyZ12", "mot de passe : abcd1234"},
			Near: []string{"Reset your password here", "password:", "spinning class", "PIN is ok", "passcode is"},
		},
		"otp": {
			Hits: []string{"Your sign-in code is 123456", "OTP 123456", "verification code: 482913", "Use 998877 as your login code", "Two-factor code 5551234"},
			Near: []string{"Order 123456 shipped", "sign-in code expired", "hotpot 123456", "code 123456", "one-time payment"},
		},
		"recovery_code": {
			Hits: []string{"Backup codes: 1111-2222 3333-4444", "your recovery key", "the seed phrase", "A1B2C3D4\nE5F6G7H8\nJ9K0L1M2\nN3P4Q5R6\nS7T8U9V0", `A1B2C3D4\nE5F6G7H8\nJ9K0L1M2\nN3P4Q5R6\nS7T8U9V0`},
			Near: []string{"recovery plan for the garden", "A1B2C3D4\nE5F6G7H8\nJ9K0L1M2\nN3P4Q5R6", "alphabet\nbananas1\nchestnut\ndolphins\nelephant", "recover your things later"},
		},
		"card_number": {
			Hits: []string{"4111 1111 1111 1111", "5555-5555-5555-4444", "3782 822463 10005", "2223003122003222", "card 4111111111111111 on file"},
			Near: []string{"card ending 1111", "4111 1111 1111 1112", "phone 204-555-0142", "1234 5678 9012 3456", "reference 20261214093000"},
		},
		"bank": {
			Hits: []string{"Transit 01234, institution 001, account 1234567", ibanFictional, "12345-678", "Direct deposit account 00123456789"},
			Near: []string{"customer number 1234567", "bank holiday on 2026-12-25", "swift reply time", "routing slip", "account 1234567"},
		},
		"sin": {
			Hits: []string{"SIN " + sin, sinFmt, sinSp, "social insurance number: " + sin, "NAS " + sin, "SSN 123-45-6789"},
			Near: []string{"phone 204-555-0142", "business " + sin, "basin " + sin, "SIN " + breakLuhn(sin), "NASA " + sin, "code " + sin},
		},
		"drivers_licence": {
			Hits: []string{"Driver's licence: TEST-0000-ZZ", "licence number AB123456", "DL# 12345678", "permis de conduire X1234567", "drivers license no. T12345678"},
			Near: []string{"licence renewal reminder", "driver's license expires soon", "DL# none", "licence number 12", "licence number due in May"},
		},
		"passport": {
			Hits: []string{"Passport A1234567", "Renew passport 2027", "passport no. 12345678", "Passport: XX000000"},
			Near: []string{"passport office is closed", "my passport photo", "A1234567 and nothing else", "passport" + strings.Repeat(".", 41) + "A1234567"},
		},
		"health_card": {
			Hits: []string{"Health card 1234 567 890", "PHIN 123456789", "healthcard: 987654321", "health-card A1234567"},
			Near: []string{"health card renewal", "Dolphin 123456789", "morphine 123456789", "PHIN" + strings.Repeat(".", 41) + "123456789"},
		},
	}
}

// kindOrder is the order tests walk the kinds in.
var kindOrder = []string{"licence_key", "api_token", "private_key", "password", "otp", "recovery_code", "card_number", "bank", "sin", "drivers_licence", "passport", "health_card"}

// planted is one short text per kind that hits alone and is safe to put in a
// title and look for in JSON.
func planted() map[string]string {
	out := map[string]string{}
	for kind, f := range fixtures() {
		out[kind] = f.Hits[0]
	}
	out["bank"] = "Transit 01234, institution 001, account 1234567"
	return out
}
