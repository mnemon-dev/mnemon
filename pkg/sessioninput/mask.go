package sessioninput

import (
	"regexp"
	"strings"
)

var (
	cardPattern     = regexp.MustCompile(`\b\d(?:[ -]?\d){12,18}\b`)
	ssnPattern      = regexp.MustCompile(`\b(\d{3})-(\d{2})-(\d{4})\b`)
	ibanPattern     = regexp.MustCompile(`\b[A-Z]{2}\d{2}(?: ?[A-Z0-9]{4}){2,7}(?: ?[A-Z0-9]{1,4})?\b`)
	secretPattern   = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}|\bAKIA[0-9A-Z]{16}\b|\bgh[pousr]_[A-Za-z0-9]{36,}\b|\bxox[abprs]-\d+-[A-Za-z0-9-]{10,}|\beyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}|-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?(?:-----END [A-Z ]*PRIVATE KEY-----|$)`)
	passwordPattern = regexp.MustCompile(`(?i)\b(password|passwd|passcode|pin(?: code)?)(\s*(?:is|:|=)\s*)([^\s"'.,;\[\]<>{}()]{4,})`)
	emailPattern    = regexp.MustCompile(`\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b`)
	phonePattern    = regexp.MustCompile(`(?:\+\d{1,3}[ .-]?)?(?:\(\d{3}\)|\b\d{3})[ .-]\d{3}[ .-]\d{4}\b`)
	accountPattern  = regexp.MustCompile(`(?i)(\b(?:bank\s+)?(?:account|acct)(?:\s+(?:number|no\.?|#))?\s*(?:is\s+|:\s*|=\s*|#\s*)?)(\d(?:[ -]?\d){7,16})\b`)
	passportPattern = regexp.MustCompile(`(?i)(\bpassport(?:\s+(?:number|no\.?|#))?\s*(?:is\s+|:\s*|=\s*|#\s*)?)([A-Z0-9]{6,15})\b`)
	licensePattern  = regexp.MustCompile(`(?i)(\b(?:driver'?s?\s+)?licen[cs]e(?:\s+(?:number|no\.?|#))?\s*(?:is\s+|:\s*|=\s*|#\s*)?)([A-Z0-9][A-Z0-9-]{4,19})\b`)
)

const (
	featSecret uint16 = 1 << iota
	featPassKw
	featPassSep
	featPassVal
	featIBAN
	featSSN
	featEmail
	featAccountKw
	featPassportKw
	featLicenseKw
	featCard
	featPhone
)

func isDigitByte(b byte) bool {
	return b >= '0' && b <= '9'
}

func isWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_'
}

func isEmailLocalByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
		b == '.' || b == '_' || b == '%' || b == '+' || b == '-'
}

func isEmailDomainByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
		b == '.' || b == '-'
}

func isPhoneSepByte(b byte) bool {
	return b == ' ' || b == '.' || b == '-'
}

func hasPasswordValueByte(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if (b >= '0' && b <= '9') || b == '!' || b == '@' || b == '#' || b == '$' || b == '%' ||
			b == '^' || b == '&' || b == '*' || b == '+' || b == '=' || b == '?' || b == '~' || b == '-' {
			return true
		}
	}
	return false
}

func scanMaskFeatures(text string) (flags uint16, digits int) {
	n := len(text)
	if n < 6 {
		return 0, 0
	}
	cardRun := 0
	for i := 0; i < n; i++ {
		b := text[i]
		if b >= '0' && b <= '9' {
			digits++
			flags |= featPassVal
			cardRun++
			if cardRun >= 13 {
				flags |= featCard
			}
			continue
		}
		if cardRun > 0 && (b == ' ' || b == '-') && i+1 < n && isDigitByte(text[i+1]) {
		} else {
			cardRun = 0
		}
		if b >= 0x80 {
			if (b == 0xC5 && i+1 < n && text[i+1] == 0xBF) || (b == 0xE2 && i+2 < n && text[i+1] == 0x84 && text[i+2] == 0xAA) {
				flags |= featPassKw | featPassSep | featAccountKw | featPassportKw | featLicenseKw
			}
			continue
		}
		if b >= 'A' && b <= 'Z' && i+15 <= n && text[i+1] >= 'A' && text[i+1] <= 'Z' && isDigitByte(text[i+2]) && isDigitByte(text[i+3]) && (i == 0 || !isWordByte(text[i-1])) {
			flags |= featIBAN
		}
		switch b {
		case ' ', '.':
			if i >= 7 && i+4 < n && isPhoneSepByte(text[i-4]) &&
				isDigitByte(text[i-1]) && isDigitByte(text[i-2]) && isDigitByte(text[i-3]) &&
				isDigitByte(text[i+1]) && isDigitByte(text[i+2]) && isDigitByte(text[i+3]) && isDigitByte(text[i+4]) &&
				(text[i-5] == ')' || isDigitByte(text[i-5])) {
				flags |= featPhone
			}
		case '-':
			flags |= featPassVal
			if i >= 3 && i+7 < n && text[i+3] == '-' &&
				isDigitByte(text[i-3]) && isDigitByte(text[i-2]) && isDigitByte(text[i-1]) &&
				isDigitByte(text[i+1]) && isDigitByte(text[i+2]) &&
				isDigitByte(text[i+4]) && isDigitByte(text[i+5]) && isDigitByte(text[i+6]) && isDigitByte(text[i+7]) {
				flags |= featSSN
			}
			if i >= 7 && i+4 < n && isPhoneSepByte(text[i-4]) &&
				isDigitByte(text[i-1]) && isDigitByte(text[i-2]) && isDigitByte(text[i-3]) &&
				isDigitByte(text[i+1]) && isDigitByte(text[i+2]) && isDigitByte(text[i+3]) && isDigitByte(text[i+4]) &&
				(text[i-5] == ')' || isDigitByte(text[i-5])) {
				flags |= featPhone
			}
			if i+27 <= n && text[i+1] == '-' && text[i+2] == '-' && text[i+3] == '-' && text[i+4] == '-' &&
				text[i+5] == 'B' && text[i+6] == 'E' && text[i+7] == 'G' && text[i+8] == 'I' && text[i+9] == 'N' && text[i+10] == ' ' {
				flags |= featSecret
			}
		case '@':
			flags |= featPassVal
			if i >= 1 && i+4 < n && isEmailLocalByte(text[i-1]) && isEmailDomainByte(text[i+1]) {
				flags |= featEmail
			}
		case ':':
			flags |= featPassSep
		case '=':
			flags |= featPassSep | featPassVal
		case '!', '#', '$', '%', '^', '&', '*', '+', '?', '~':
			flags |= featPassVal
		case 's':
			if i+23 <= n && text[i+1] == 'k' && text[i+2] == '-' && (i == 0 || !isWordByte(text[i-1])) {
				flags |= featSecret
			}
		case 'g':
			if i+40 <= n && text[i+1] == 'h' && text[i+3] == '_' && (i == 0 || !isWordByte(text[i-1])) {
				c := text[i+2]
				if c == 'p' || c == 'o' || c == 'u' || c == 's' || c == 'r' {
					flags |= featSecret
				}
			}
		case 'x':
			if i+17 <= n && text[i+1] == 'o' && text[i+2] == 'x' && text[i+4] == '-' && (i == 0 || !isWordByte(text[i-1])) {
				c := text[i+3]
				if c == 'a' || c == 'b' || c == 'p' || c == 'r' || c == 's' {
					flags |= featSecret
				}
			}
		case 'e':
			if i+32 <= n && text[i+1] == 'y' && text[i+2] == 'J' && (i == 0 || !isWordByte(text[i-1])) {
				flags |= featSecret
			}
		case 'p', 'P':
			if i == 0 || !isWordByte(text[i-1]) {
				if i+8 <= n && (text[i+1]|0x20) == 'i' && (text[i+2]|0x20) == 'n' {
					flags |= featPassKw
				}
				if i+11 <= n && (text[i+1]|0x20) == 'a' && (text[i+2]|0x20) == 's' && (text[i+3]|0x20) == 's' {
					flags |= featPassKw
					if i+14 <= n && (text[i+4]|0x20) == 'p' && (text[i+5]|0x20) == 'o' && (text[i+6]|0x20) == 'r' && (text[i+7]|0x20) == 't' {
						flags |= featPassportKw
					}
				}
			}
		case 'i', 'I':
			if i+1 < n && (text[i+1]|0x20) == 's' {
				flags |= featPassSep
			}
		case 'a', 'A':
			if b == 'A' && i+20 <= n && text[i+1] == 'K' && text[i+2] == 'I' && text[i+3] == 'A' && (i == 0 || !isWordByte(text[i-1])) {
				flags |= featSecret
			}
			if (i == 0 || !isWordByte(text[i-1])) && i+12 <= n && (text[i+1]|0x20) == 'c' && (text[i+2]|0x20) == 'c' && ((text[i+3]|0x20) == 't' || (text[i+3]|0x20) == 'o') {
				flags |= featAccountKw
			}
		case 'l', 'L':
			if (i == 0 || !isWordByte(text[i-1])) && i+12 <= n && (text[i+1]|0x20) == 'i' && (text[i+2]|0x20) == 'c' &&
				(text[i+3]|0x20) == 'e' && (text[i+4]|0x20) == 'n' && ((text[i+5]|0x20) == 'c' || (text[i+5]|0x20) == 's') && (text[i+6]|0x20) == 'e' {
				flags |= featLicenseKw
			}
		}
	}
	return flags, digits
}

func replaceSubmatches(text string, re *regexp.Regexp, fn func(src string, idx []int, sb *strings.Builder) bool) string {
	matches := re.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text
	}
	var sb strings.Builder
	changed := false
	last := 0
	for _, idx := range matches {
		var tmp strings.Builder
		if !fn(text, idx, &tmp) {
			continue
		}
		if !changed {
			sb.Grow(len(text))
			changed = true
		}
		sb.WriteString(text[last:idx[0]])
		sb.WriteString(tmp.String())
		last = idx[1]
	}
	if !changed {
		return text
	}
	sb.WriteString(text[last:])
	return sb.String()
}

func compactLast4WithDigit(s string) (last4 [4]byte, ok bool) {
	count := 0
	sawDigit := false
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b == ' ' || b == '-' {
			continue
		}
		if b >= '0' && b <= '9' {
			sawDigit = true
		}
		if count < 4 {
			last4[count] = b
		} else {
			last4[0], last4[1], last4[2], last4[3] = last4[1], last4[2], last4[3], b
		}
		count++
	}
	return last4, sawDigit && count >= 4
}

func maskIDRule(text, kind string, re *regexp.Regexp) string {
	return replaceSubmatches(text, re, func(src string, idx []int, sb *strings.Builder) bool {
		val := src[idx[4]:idx[5]]
		if len(val) > 0 && val[len(val)-1] == '-' {
			val = strings.TrimRight(val, "-")
			if len(val) < 5 {
				return false
			}
		}
		last4, ok := compactLast4WithDigit(val)
		if !ok {
			return false
		}
		sb.WriteString(src[idx[2]:idx[3]])
		sb.WriteByte('[')
		sb.WriteString(kind)
		sb.WriteString(" ending ")
		sb.Write(last4[:])
		sb.WriteByte(']')
		return true
	})
}

func maskSensitive(text string) string {
	flags, digits := scanMaskFeatures(text)
	if flags == 0 {
		return text
	}
	const passMask = featPassKw | featPassSep | featPassVal
	runSecret := flags&featSecret != 0
	runPass := flags&passMask == passMask
	runIBAN := flags&featIBAN != 0
	runSSN := flags&featSSN != 0
	runEmail := flags&featEmail != 0
	runAcct := flags&featAccountKw != 0 && digits >= 8
	runPassp := flags&featPassportKw != 0 && digits >= 1
	runLic := flags&featLicenseKw != 0 && digits >= 1
	runCard := flags&featCard != 0
	runPhone := flags&featPhone != 0
	if !runSecret && !runPass && !runIBAN && !runSSN && !runEmail && !runAcct && !runPassp && !runLic && !runCard && !runPhone {
		return text
	}
	if runSecret {
		text = secretPattern.ReplaceAllString(text, "[secret]")
	}
	if runPass {
		text = replaceSubmatches(text, passwordPattern, func(src string, idx []int, sb *strings.Builder) bool {
			if !hasPasswordValueByte(src[idx[6]:idx[7]]) {
				return false
			}
			sb.WriteString(src[idx[2]:idx[3]])
			sb.WriteString(src[idx[4]:idx[5]])
			sb.WriteString("[hidden]")
			return true
		})
	}
	if runIBAN {
		text = replaceSubmatches(text, ibanPattern, func(src string, idx []int, sb *strings.Builder) bool {
			var buf [36]byte
			n := 0
			for i := idx[0]; i < idx[1]; i++ {
				b := src[i]
				if b == ' ' {
					continue
				}
				if n >= len(buf) {
					return false
				}
				buf[n] = b
				n++
			}
			if !ibanValidBytes(buf[:n]) {
				return false
			}
			sb.WriteString("[IBAN ending ")
			sb.Write(buf[n-4 : n])
			sb.WriteByte(']')
			return true
		})
	}
	if runSSN {
		text = replaceSubmatches(text, ssnPattern, func(src string, idx []int, sb *strings.Builder) bool {
			area := src[idx[2]:idx[3]]
			group := src[idx[4]:idx[5]]
			serial := src[idx[6]:idx[7]]
			if area == "000" || area == "666" || area[0] == '9' || group == "00" || serial == "0000" {
				return false
			}
			sb.WriteString("[SSN ending ")
			sb.WriteString(serial)
			sb.WriteByte(']')
			return true
		})
	}
	if runEmail {
		text = emailPattern.ReplaceAllString(text, "[email]")
	}
	if runAcct {
		text = maskIDRule(text, "account", accountPattern)
	}
	if runPassp {
		text = maskIDRule(text, "passport", passportPattern)
	}
	if runLic {
		text = maskIDRule(text, "license", licensePattern)
	}
	if runCard {
		text = replaceSubmatches(text, cardPattern, func(src string, idx []int, sb *strings.Builder) bool {
			match := src[idx[0]:idx[1]]
			var digitsBuf [20]byte
			n := 0
			sawSpace := false
			sawHyphen := false
			for i := 0; i < len(match); i++ {
				switch match[i] {
				case ' ':
					sawSpace = true
				case '-':
					sawHyphen = true
				default:
					if n >= len(digitsBuf) {
						return false
					}
					digitsBuf[n] = match[i]
					n++
				}
			}
			if (sawSpace && sawHyphen) || !luhnValidBytes(digitsBuf[:n]) {
				return false
			}
			sb.WriteString("[card ending ")
			sb.Write(digitsBuf[n-4 : n])
			sb.WriteByte(']')
			return true
		})
	}
	if runPhone {
		text = replaceSubmatches(text, phonePattern, func(src string, idx []int, sb *strings.Builder) bool {
			match := src[idx[0]:idx[1]]
			var last4 [4]byte
			pos := 3
			for i := len(match) - 1; i >= 0 && pos >= 0; i-- {
				if isDigitByte(match[i]) {
					last4[pos] = match[i]
					pos--
				}
			}
			if pos >= 0 {
				return false
			}
			sb.WriteString("[phone ending ")
			sb.Write(last4[:])
			sb.WriteByte(']')
			return true
		})
	}
	return text
}

func luhnValid(digits string) bool {
	return luhnValidBytes([]byte(digits))
}

func luhnValidBytes(digits []byte) bool {
	sum := 0
	for i := len(digits) - 1; i >= 0; i-- {
		d := int(digits[i] - '0')
		if (len(digits)-1-i)%2 == 1 {
			if d *= 2; d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	return sum%10 == 0
}

func ibanValid(iban string) bool {
	return ibanValidBytes([]byte(iban))
}

func ibanValidBytes(iban []byte) bool {
	if len(iban) < 15 || len(iban) > 34 {
		return false
	}
	remainder := 0
	for i := 0; i < len(iban); i++ {
		idx := i + 4
		if idx >= len(iban) {
			idx -= len(iban)
		}
		c := iban[idx]
		switch {
		case c >= '0' && c <= '9':
			remainder = (remainder*10 + int(c-'0')) % 97
		case c >= 'A' && c <= 'Z':
			remainder = (remainder*100 + int(c-'A'+10)) % 97
		default:
			return false
		}
	}
	return remainder == 1
}
