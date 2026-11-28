package mozilla

import "testing"

// The challenge script's init call comes in two shapes — the legacy
// one-liner and the newer multi-line call with comments — and both must
// yield the challenge list and the token.
func TestParseChallengeInit(t *testing.T) {
	const prefix = "p.m1.fastly-masque.net/_fs-ch-AbC123"
	const challenges = `[{"ty":"pow","data":{"base":"abc","hash":"deadbeef","hmac":"hm","expires":"ex"}}]`
	scripts := map[string]string{
		"legacy": `var a=1; init(` + challenges + `, "token-1", "` + prefix + `");`,
		"new":    "var noise={init:function(){}};something.init([1,2]);\ninit(\n  " + challenges + ",\n  \"token-2\",\n  \"" + prefix + "\",\n  true // trailing comment\n);",
	}
	for name, script := range scripts {
		chs, token, err := parseChallengeInit(script, prefix)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if token == "" {
			t.Fatalf("%s: empty token", name)
		}
		if len(chs) != 1 || chs[0]["ty"] != "pow" {
			t.Fatalf("%s: wrong challenges %+v", name, chs)
		}
	}
	if _, _, err := parseChallengeInit("no init here at all", prefix); err == nil {
		t.Fatal("a script without an init call must fail")
	}
}

func TestParseChallengeInitUsesLastMatchingCompleteCall(t *testing.T) {
	const prefix = "/_fs-ch-Current"
	script := "init([], \"placeholder\", \"" + prefix + "\");" +
		"init([{\"ty\":\"pat\",\"data\":{}}], \"old-token\", \"" + prefix + "\");" +
		"init([{\"ty\":\"captcha\",\"data\":{}}], \"current-token\", \"" + prefix + "\", true);" +
		"init([{\"ty\":\"pow\",\"data\":{}}], \"other-token\", \"/_fs-ch-Other\");"
	challenges, token, err := parseChallengeInit(script, prefix)
	if err != nil || token != "current-token" || len(challenges) != 1 || challenges[0]["ty"] != "captcha" {
		t.Fatalf("selected a placeholder, stale token or different asset: token=%q err=%v", token, err)
	}
}

func TestParseChallengeInitRejectsIncompleteOrUnrelatedCalls(t *testing.T) {
	for _, script := range []string{
		"init([], \"token\", \"/_fs-ch-Current\");",
		"init([{\"ty\":\"captcha\"}], \"\", \"/_fs-ch-Current\");",
		"init([{\"ty\":\"captcha\"}], \"token\", \"/_fs-ch-Other\");",
		"init([{}], \"token\", \"/_fs-ch-Current\");",
		"init([{\"ty\":\"captcha\"}], \"token\", \"/_fs-ch-Current\" + variable);",
	} {
		if _, _, err := parseChallengeInit(script, "/_fs-ch-Current"); err == nil {
			t.Fatalf("accepted invalid init: %s", script)
		}
	}
}
