package patchverification

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

func TestCredentialMatcher(test *testing.T) {
	highEntropy := "k9Xm" + "P2vL" + "8qR5" + "nZ4w" + "T7yB" + "3cF6"
	hexSecret := "9f86d081" + "884c7d65" + "9a2feaa0" + "c55ad015"
	jwtToken := "ey" + "JhbGciOiJIUzI1NiJ9." + "ey" + "JzdWIiOiIxMjM0NTYifQ." + strings.Repeat("Ab9_", 6)
	awsKey := "AK" + "IA" + "IOSFODNN7REALKEY"
	basicSecret := base64.StdEncoding.EncodeToString([]byte("admin:" + highEntropy))
	cases := []struct {
		name, content string
		want          bool
	}{
		{"empty document", "", false},
		{"identifiers", "var password string\nfunc getPassword() {}\n", false},
		{"schema", `{"password":{"type":"string"}}`, false},
		{"schema metadata", `{"password":{"type":"string","description":"Password input","minLength":8,"writeOnly":true}}`, false},
		{"schema empty default", `{"password":{"type":"string","default":""}}`, false},
		{"schema placeholder default", `{"password":{"type":"string","default":"${PASSWORD}"}}`, false},
		{"multiline schema", "{\n\"password\":\n{\"type\":\"string\"}\n}", false},
		{"schema array", `{"password":[]}`, false},
		{"empty strings", `{"password":"","client_secret":""}`, false},
		{"empty single quote", `password = ''`, false},
		{"empty raw string", "password := ``", false},
		{"null", `{"password":null}`, false},
		{"nil", "password := nil", false},
		{"identifier reference", "password := candidate", false},
		{"qualified reference", "password := config.Password", false},
		{"go environment", `password := os.Getenv("PASSWORD")`, false},
		{"go environment lookup", `password, ok := os.LookupEnv("PASSWORD")`, false},
		{"python environment", `password = os.environ["PASSWORD"]`, false},
		{"python environment lookup", `password = os.getenv('PASSWORD')`, false},
		{"python environment get", `password = os.environ.get("PASSWORD")`, false},
		{"javascript environment", "clientSecret = process.env.CLIENT_SECRET;", false},
		{"javascript bracket environment", `apiKey = process.env["API_KEY"]`, false},
		{"C environment", `password = getenv("PASSWORD");`, false},
		{"java environment", `password = System.getenv("PASSWORD");`, false},
		{"rust environment", `password = std::env::var("PASSWORD")`, false},
		{"shell environment", "PASSWORD=$PASSWORD", false},
		{"shell braced environment", `password="${PASSWORD}"`, false},
		{"single quoted placeholder", `password='${PASSWORD}'`, false},
		{"windows environment", "password=%PASSWORD%", false},
		{"authorization environment", "Authorization: Bearer ${ACCESS_TOKEN}", false},
		{"JSON authorization environment", `{"Authorization":"Bearer ${ACCESS_TOKEN}"}`, false},
		{"short placeholder literal", `password = "x"`, false},
		{"low-entropy test literal", `password = "pass"`, false},
		{"config key mapping", `"MYSQL_PASSWORD": "pass"`, false},
		{"dsn prefix concatenation", `params = append(params, "password="+escapeConnectionParameter(meta.Password))`, false},
		{"test bearer placeholder", "Authorization: Bearer test-token", false},
		{"test basic placeholder", "Authorization: Basic dXNlcjpwYXNzd29yZA==", false},
		{"authorization endpoint url", `{"authorization_endpoint":"https://trusted.example/oauth2/v2.0/authorize"}`, false},
		{"aws example key", "AK" + "IAIOSFODNN7EXAMPLE", false},
		{"benign url userinfo", "https://" + "user" + ":" + "password" + "@localhost:5432/mydb", false},
		{"high-entropy literal", `password = "` + highEntropy + `"`, true},
		{"Go high-entropy literal", `password := "` + highEntropy + `"`, true},
		{"Go raw high-entropy literal", "password := `" + highEntropy + "`", true},
		{"bare high-entropy literal", "password=" + highEntropy, true},
		{"multiline high-entropy literal", "password =\n\"" + highEntropy + "\"", true},
		{"JSON high-entropy literal", `{"password":"` + highEntropy + `"}`, true},
		{"prefixed JSON high-entropy literal", `{"DB_PASSWORD":"` + highEntropy + `"}`, true},
		{"hex api key", `api_key: ` + hexSecret, true},
		{"access token", `accessToken = "` + highEntropy + `"`, true},
		{"refresh token", `refresh-token: ` + highEntropy, true},
		{"client secret", `client_secret = "` + highEntropy + `"`, true},
		{"authorization bearer secret", "Authorization: Bearer " + highEntropy, true},
		{"authorization basic secret", "Authorization: Basic " + basicSecret, true},
		{"shell default secret", `password="${PASSWORD:-` + highEntropy + `}"`, true},
		{"lookup default secret", `password = os.getenv("PASSWORD", "` + highEntropy + `")`, true},
		{"lookup suffix secret", `password := os.Getenv("PASSWORD") + "` + highEntropy + `"`, true},
		{"schema default secret", `{"password":{"type":"string","default":"` + highEntropy + `"}}`, true},
		{"schema enum secret", `{"password":{"type":"string","enum":["` + highEntropy + `"]}}`, true},
		{"array value secret", `{"password":["` + highEntropy + `"]}`, true},
		{"embedded url secret", "https://admin:" + highEntropy + "@db.example.com:5432/app", true},
		{"jwt token", jwtToken, true},
		{"aws access key", awsKey, true},
		{"private key", "-----BEGIN " + "PRIVATE KEY-----\nsynthetic-fixture-only", true},
		{"RSA private key", "-----BEGIN RSA " + "PRIVATE KEY-----\nsynthetic-fixture-only", true},
		{"EC private key", "-----BEGIN EC " + "PRIVATE KEY-----\nsynthetic-fixture-only", true},
		{"OpenSSH private key", "-----BEGIN OPENSSH " + "PRIVATE KEY-----\nsynthetic-fixture-only", true},
		{"PGP private key", "-----BEGIN PGP " + "PRIVATE KEY BLOCK-----\nsynthetic-fixture-only", true},
		{"personal token", "gh" + "p_" + strings.Repeat("a", 20), true},
		{"OAuth token", "gh" + "o_" + strings.Repeat("a", 20), true},
		{"user token", "gh" + "u_" + strings.Repeat("a", 20), true},
		{"server token", "gh" + "s_" + strings.Repeat("a", 20), true},
		{"refresh token format", "gh" + "r_" + strings.Repeat("a", 20), true},
		{"fine grained token", "github" + "_pat_" + strings.Repeat("a", 20), true},
		{"API token format", "s" + "k-" + strings.Repeat("a", 20), true},
		{"project API token", "s" + "k-proj-" + strings.Repeat("a", 20), true},
	}
	for _, scenario := range cases {
		test.Run(scenario.name, func(test *testing.T) {
			encoded, err := json.Marshal(map[string]string{"text": scenario.content})
			if err != nil {
				test.Fatal(err)
			}
			for index, content := range []string{scenario.content, string(encoded), "\x00" + scenario.content + "\x00"} {
				matcher := CredentialMatcher{}
				if matcher.MatchString(content) != scenario.want || matcher.Match([]byte(content)) != scenario.want {
					test.Fatalf("credential screening disagrees with the expected classification for encoding %d", index)
				}
			}
		})
	}
}
