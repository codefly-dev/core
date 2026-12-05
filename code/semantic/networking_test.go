package semantic

import (
	"context"
	"testing"
)

func TestNetworkingChecksAuthoredCallersAndEndpoints(t *testing.T) {
	for _, test := range []struct {
		path, source string
		rules        []string
	}{
		{"client_test.go", "package client\nimport web \"net/http\"\nfunc get(){web.Get(dest)}", []string{NetworkRuleRawCall}},
		{"main.go", "package client\nconst baseURL = \"https://fixture.invalid\"\n", []string{NetworkRuleEndpoint}},
		{"client.tsx", "export const Page = () => <button onClick={() => globalThis.fetch(path)}>go</button>", []string{NetworkRuleRawCall}},
		{"alias.ts", "import { request as send } from 'node:https'; send(path);", []string{NetworkRuleRawCall}},
		{"axios.js", "import api from 'axios'; api.post(route, msg);", []string{NetworkRuleRawCall}},
		{"alias_test.go", "package c\nimport web \"net/http\"\nfunc f(client *web.Client){send:=client.Do; send(req)}", []string{NetworkRuleRawCall}},
		{"qualified.ts", "const ask=globalThis.fetch;ask(route)", []string{NetworkRuleRawCall}},
		{"shadow.js", "function fetch() {return 1};fetch()", nil},
		{"smoke.sh", "echo 'curl -s URL'\ncurl --fail \"$endpoint\"\n", []string{NetworkRuleRawCall}},
		{"sentinel.go", "package c\nimport web \"net/http\"\nfunc f(){web.Get(\"https://192.0.2.10/resource\")}", []string{NetworkRuleRawCall, NetworkRuleEndpoint}},

		{"continuation.ts", "fetch(target).then(read).catch(recover)", []string{NetworkRuleRawCall}},
		{"computed.ts", "globalThis['fetch'](target)", []string{NetworkRuleRawCall}},
		{"client.py", "from requests import get as read\nread(route)\n", []string{NetworkRuleRawCall}},
		{"lib.rs", "fn call() { reqwest::get(route); }", []string{NetworkRuleRawCall}},
		{"client.ts", "const helpLink = 'https://example.invalid/docs';\nservice.read(opts);", nil},
		{"server.go", "package svc\nimport \"net/http\"\nfunc receive(w http.ResponseWriter, r *http.Request) {}", nil},
	} {
		t.Run(test.path, func(t *testing.T) {
			got, supported, err := New().Networking(context.Background(), test.path, []byte(test.source))
			if err != nil || !supported || len(got) != len(test.rules) {
				t.Fatalf("findings=%v supported=%v err=%v", got, supported, err)
			}
			for i, want := range test.rules {
				if got[i].Rule != want || got[i].Line == 0 {
					t.Errorf("finding %v, want %s", got[i], want)
				}
			}
		})
	}
}

func TestNetworkingReadsModernGoAndTypeScript(t *testing.T) {
	for _, test := range []struct {
		file, source string
		line         uint
	}{
		{"main.go", "package p\nimport \"net/http\"\nvar label = new(\"gate-x\")\nfunc probe(){http.Get(route)}", 4},
		{"client.ts", "export type * from './contracts.js';\nexport const send = () => fetch(target);", 2},
		{"client.tsx", "const run = async (fn: Fn) => ({ ...await fn<typeof import('./types')>() });\nfetch(route);", 2},
	} {
		findings, ok, err := New().Networking(context.Background(), test.file, []byte(test.source))
		if err != nil || !ok || len(findings) != 1 || findings[0].Line != test.line || findings[0].Rule != NetworkRuleRawCall {
			t.Errorf("%s: got %+v, supported %v, err %v", test.file, findings, ok, err)
		}
	}
}

func TestNetworkingKeepsTargetCredentialsOutOfFindings(t *testing.T) {
	got, _, err := New().Networking(context.Background(), "file.ts", []byte("export const endpoint = 'https://user:private@edge.test/api?token=secret'"))
	if err != nil || len(got) != 1 || got[0].Symbol != "https://edge.test" {
		t.Errorf("symbol must contain only the origin: %+v %v", got, err)
	}
}
