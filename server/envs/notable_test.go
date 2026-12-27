package envs

import (
	"context"
	"reflect"
	"testing"
)

// Cases this guards: a service's database variable guessed as DATABASE_URL (it is MARKET_DATA_DB_URL), a different dev admin list
// causing 403s, and SERVER_MODE=dev turning JWT off so tests pass falsely. The summary picks only these three kinds, and shows only
// environment hosts and short mode values.
func TestNotableSettings(t *testing.T) {
	hosts := environmentHosts([]*Connection{{Endpoints: []Endpoint{{Host: "marketdata.cluster-x.rds.amazonaws.com", Port: 5432}, {Host: "dev.internal", Port: 443}}}}, "https://api.dev.example.com")
	vars := map[string]string{
		"MARKET_DATA_DB_URL":         "postgres://md:pw@marketdata.cluster-x.rds.amazonaws.com:5432/md",
		"UPSTREAM":                   "https://api.dev.example.com/v1",
		"OTHER_UPSTREAM":             "https://notapi.dev.example.com",
		"SERVER_MODE":                "dev",
		"NODE_ENV":                   "development",
		"AUTH_BYPASS":                "true",
		"SKIP_JWT_CHECK":             "1",
		"SESSION_MODE":               "cookie-value-long",
		"ANALYTICS_ADMIN_MEMBER_IDS": "m_1,m_2",
		"CORS_ALLOWED_ORIGINS":       "https://app.dev.example.com",
		"PORT":                       "8080",
		"DEEPSEEK_API_KEY":           "sk-xxxx",
		"LOG_LEVEL":                  "debug",
	}
	got, more := NotableSettings(vars, hosts)
	want := []NotableSetting{
		{Key: "MARKET_DATA_DB_URL", Kind: NotableConnection, Host: "marketdata.cluster-x.rds.amazonaws.com"},
		{Key: "UPSTREAM", Kind: NotableConnection, Host: "api.dev.example.com"},
		{Key: "AUTH_BYPASS", Kind: NotableMode, Value: "true"},
		{Key: "NODE_ENV", Kind: NotableMode, Value: "development"},
		{Key: "SERVER_MODE", Kind: NotableMode, Value: "dev"},
		{Key: "SESSION_MODE", Kind: NotableMode},
		{Key: "SKIP_JWT_CHECK", Kind: NotableMode, Value: "1"},
		{Key: "ANALYTICS_ADMIN_MEMBER_IDS", Kind: NotablePermission},
		{Key: "CORS_ALLOWED_ORIGINS", Kind: NotablePermission},
	}
	if more != 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v (more %d)\nwant %+v", got, more, want)
	}

	many := map[string]string{}
	for _, k := range []string{"A", "B", "C", "D", "E", "F", "G", "H", "I", "J", "K", "L", "M", "N", "O", "P", "Q"} {
		many[k+"_URL"] = "http://dev.internal/" + k
	}
	if got, more := NotableSettings(many, hosts); len(got) != maxNotable || more != 17-maxNotable {
		t.Fatalf("cap is %d, the rest only counted: %d %d", maxNotable, len(got), more)
	}
}

// View's services carry notable settings; ECS imports carry the deployed image.
func TestViewCarriesNotableSettings(t *testing.T) {
	pool := openTestDBs(t, 1)[0]
	ctx := context.Background()
	seedTenant(t, pool, "t1", 1)
	store := NewStore(pool)
	svc := NewService(store, testCipher(t), NewRelay(store, "", ""), nil, Config{})
	env, err := svc.CreateEnvironment(ctx, "t1", "dev", "https://dev.example.com")
	if err != nil {
		t.Fatal(err)
	}
	conn, _, err := svc.CreateConnection(ctx, "t1", "dev", "aws")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.SetEndpoints(ctx, "t1", "dev", conn.ID, []Endpoint{{"db.internal", 5432}}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.PutDotenv(ctx, "t1", "dev", "router", "DATABASE_URL=postgres://a:b@db.internal:5432/x\nSERVER_MODE=dev\nPORT=80\n"); err != nil {
		t.Fatal(err)
	}
	v, err := svc.View(ctx, env)
	if err != nil {
		t.Fatal(err)
	}
	want := []NotableSetting{{Key: "DATABASE_URL", Kind: NotableConnection, Host: "db.internal"}, {Key: "SERVER_MODE", Kind: NotableMode, Value: "dev"}}
	if len(v.Services) != 1 || !reflect.DeepEqual(v.Services[0].Notable, want) {
		t.Fatalf("notable: %+v", v.Services)
	}
	if v.Connections[0].RTTMs != nil {
		t.Fatalf("a disconnected connector has no round-trip time: %v", *v.Connections[0].RTTMs)
	}
}
