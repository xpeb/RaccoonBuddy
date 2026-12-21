package pool

import (
	"testing"

	"github.com/rsfree/xhx2api/internal/auth"
)

// TestListExposesPhoneAndPaid 守「面板账号表按手机号识别 + 区分付费号/普号」：
// Entry 必须带出手机号与会员标识（此前只暴露 has_phone 布尔，面板只能拿昵称
// 当主标识，重名多、没法搜手机号）。
func TestListExposesPhoneAndPaid(t *testing.T) {
	p := New(Config{StateFile: t.TempDir() + "/state.json"})
	p.SyncToDir([]*auth.Auth{
		{Data: auth.Data{UID: "7772869", Nickname: "RaccoonAva", AccessToken: "t1",
			Phone: "18550288233", Nation: "86", Paid: true, PaidUntil: "2027-12-16T23:59:59+08:00"}},
		{Data: auth.Data{UID: "8569828", Nickname: "RaccoonAndrew", AccessToken: "t2",
			Phone: "16290401946", Nation: "86"}},
	})
	got := map[string]Entry{}
	for _, e := range p.List() {
		got[e.UID] = e
	}
	paid := got["7772869"]
	if paid.Phone != "18550288233" || !paid.Paid || paid.PaidUntil != "2027-12-16T23:59:59+08:00" {
		t.Fatalf("付费号 Entry 缺手机号/会员标识: %+v", paid)
	}
	free := got["8569828"]
	if free.Phone != "16290401946" || free.Paid || free.PaidUntil != "" {
		t.Fatalf("普号 Entry 不应带付费标识: %+v", free)
	}
}
