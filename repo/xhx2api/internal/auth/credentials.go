// credentials.go 手机号/区号的存储形态与密码登录拆分。
//
// 账号文件里的 phone 有两种历史形态：大陆号（86）存 11 位纯数字，境外号存
// "+区号+号码"（如 +85293765534）。面板输入、密码登录、调度器自动续期三处
// 必须共用同一套归一口径，否则「写进去的号」和「用来登录的号」对不上。
package auth

import "strings"

// NormalizeCredentialPhone 把面板输入的区号+手机号归一成账号文件里的存储形态。
func NormalizeCredentialPhone(nation, phone string) (storePhone, storeNation string) {
	n := strings.TrimPrefix(strings.TrimSpace(nation), "+")
	if n == "" {
		n = "86"
	}
	p := strings.NewReplacer(" ", "", "-", "", "\t", "").Replace(strings.TrimSpace(phone))
	p = strings.TrimPrefix(p, "+")
	if n == "86" {
		if len(p) > 11 && strings.HasPrefix(p, "86") {
			p = p[2:]
		}
		return p, n
	}
	if !strings.HasPrefix(p, n) {
		p = n + p
	}
	return "+" + p, n
}

// CredentialLoginParts 把存储形态的手机号拆成密码登录要的 (区号, 本地号)。
func CredentialLoginParts(phone, nation string) (string, string, bool) {
	p := strings.TrimSpace(phone)
	if p == "" {
		return "", "", false
	}
	n := strings.TrimPrefix(strings.TrimSpace(nation), "+")
	if strings.HasPrefix(p, "+") {
		digits := strings.TrimPrefix(p, "+")
		if n == "" {
			// 老文件只有 phone 没有 nation：按已知区号前缀认（目前只有 852）。
			for _, cc := range []string{"852", "853", "886"} {
				if strings.HasPrefix(digits, cc) {
					return cc, digits[len(cc):], true
				}
			}
			return "", "", false
		}
		if strings.HasPrefix(digits, n) {
			return n, digits[len(n):], true
		}
		return n, digits, true
	}
	if n == "" {
		n = "86"
	}
	return n, p, true
}
