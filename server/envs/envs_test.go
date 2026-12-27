package envs

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/aws/smithy-go"

	"github.com/parallel-preview/parallelpreview/server/boxes"
	"github.com/parallel-preview/parallelpreview/server/db"
	"github.com/parallel-preview/parallelpreview/server/migrations"
)

// openTestDBs opens n pools to the same fresh schema, each standing for one control task (skipped when TEST_POSTGRES_URI is unset).
func openTestDBs(t *testing.T, n int) []*sql.DB {
	t.Helper()
	uri := os.Getenv("TEST_POSTGRES_URI")
	if uri == "" {
		t.Skip("TEST_POSTGRES_URI not set")
	}
	schema := fmt.Sprintf("envs_test_%d", time.Now().UnixNano()%1_000_000_000)
	ctx := context.Background()
	var pools []*sql.DB
	for range n {
		pool, err := db.Open(ctx, uri, schema)
		if err != nil {
			t.Fatal(err)
		}
		pools = append(pools, pool)
	}
	if err := db.Migrate(ctx, pools[0], schema, migrations.FS); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pools[0].Exec(`DROP SCHEMA ` + schema + ` CASCADE`)
		for _, p := range pools {
			p.Close()
		}
	})
	return pools
}

func testCipher(t *testing.T) *boxes.Cipher {
	c, err := boxes.NewCipher(base64.StdEncoding.EncodeToString([]byte("01234567890123456789012345678901")))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func seedTenant(t *testing.T, pool *sql.DB, id string, gh int) {
	t.Helper()
	if _, err := pool.Exec(`INSERT INTO tenants (id, github_user_id, github_login) VALUES ($1, $2, $3)`, id, gh, id); err != nil {
		t.Fatal(err)
	}
}

func wantStatus(t *testing.T, err error, status int) {
	t.Helper()
	var ue *boxes.UserError
	if !errors.As(err, &ue) || ue.Status != status {
		t.Fatalf("want HTTP %d, got %v", status, err)
	}
}

func TestParseDotenv(t *testing.T) {
	got, err := ParseDotenv(strings.Join([]string{
		"# comment",
		"",
		"PLAIN=value",
		"export EXPORTED=yes",
		"SPACED = trimmed  # trailing comment",
		`SINGLE='raw $HOME \n'`,
		`DOUBLE="line1\nline2 \"quoted\""`,
		`MULTI="first`,
		`second"`,
		"EMPTY=",
		"URL=postgres://u:p@db.internal:5432/app?sslmode=disable#frag",
	}, "\r\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"PLAIN": "value", "EXPORTED": "yes", "SPACED": "trimmed", "SINGLE": `raw $HOME \n`,
		"DOUBLE": "line1\nline2 \"quoted\"", "MULTI": "first\nsecond", "EMPTY": "",
		"URL": "postgres://u:p@db.internal:5432/app?sslmode=disable#frag",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v\nwant %#v", got, want)
	}
	for _, bad := range []string{"NOEQUALS", "1BAD=x", `OPEN="never closed`, `Q='open`} {
		if _, err := ParseDotenv(bad); err == nil {
			t.Errorf("%q should fail to parse", bad)
		}
	}
}

func TestSuggestEndpoints(t *testing.T) {
	got := SuggestEndpoints(map[string]map[string]string{
		"api": {
			"DATABASE_URL": "postgres://u:p@mydb.abc123.ap-northeast-1.rds.amazonaws.com/app",
			"REDIS_URL":    "rediss://cache.abc.cache.amazonaws.com:6380",
			"PUBLIC_API":   "https://api.example.com",
			"PEERS":        "10.0.1.5:9000,user.svc.cluster.local:8080",
			"LOCAL":        "http://localhost:3000",
		},
		"worker": {
			"QUEUE_HOST": "mq.internal",
			"QUEUE_PORT": "5672",
			"OTHER_HOST": "nope.internal",
		},
	})
	want := []Endpoint{
		{"10.0.1.5", 9000},
		{"cache.abc.cache.amazonaws.com", 6380},
		{"mq.internal", 5672},
		{"mydb.abc123.ap-northeast-1.rds.amazonaws.com", 5432},
		{"user.svc.cluster.local", 8080},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v\nwant %v", got, want)
	}
}

// Full round of environments, connections, private addresses and service settings: the token is shown once, addresses are normalized,
// settings are stored encrypted and decrypted on claim, and the old token stops working after rotation.
func TestEnvironmentLifecycle(t *testing.T) {
	pool := openTestDBs(t, 1)[0]
	ctx := context.Background()
	seedTenant(t, pool, "t1", 1)
	seedTenant(t, pool, "t2", 2)
	store := NewStore(pool)
	svc := NewService(store, testCipher(t), NewRelay(store, "", ""), nil, Config{APIURL: "https://api.example.com", ConnectorImage: "public.ecr.aws/b2n6a1j1/connector:latest"})

	_, _, err := svc.Resolve(ctx, "t1", "dev")
	if err == nil || !strings.Contains(err.Error(), "no environments yet") {
		t.Fatalf("with no environments the error should say so: %v", err)
	}
	_, err = svc.CreateEnvironment(ctx, "t1", "Dev Env", "")
	wantStatus(t, err, http.StatusBadRequest)
	env, err := svc.CreateEnvironment(ctx, "t1", "dev", "https://dev.example.com/")
	if err != nil || env.Name != "dev" || env.ExternalBaseURL != "https://dev.example.com" {
		t.Fatalf("create: %+v %v", env, err)
	}
	_, err = svc.CreateEnvironment(ctx, "t1", "dev", "")
	wantStatus(t, err, http.StatusConflict)
	if _, err := svc.CreateEnvironment(ctx, "t2", "dev", ""); err != nil {
		t.Fatalf("another tenant may use the same name: %v", err)
	}
	_, _, err = svc.Resolve(ctx, "t1", "staging")
	wantStatus(t, err, http.StatusBadRequest)
	if !strings.Contains(err.Error(), "this account has: dev") {
		t.Fatalf("an unknown environment should list the existing ones: %v", err)
	}
	id, base, err := svc.Resolve(ctx, "t1", "dev")
	if err != nil || id != env.ID || base != "https://dev.example.com" {
		t.Fatalf("resolve: %s %s %v", id, base, err)
	}

	conn, token, err := svc.CreateConnection(ctx, "t1", "dev", "office")
	if err != nil || !strings.HasPrefix(token, "psbx_conn_") || !strings.HasPrefix(token, conn.TokenPrefix) {
		t.Fatalf("connection: %+v %q %v", conn, token, err)
	}
	if got, err := store.ConnectionByTokenHash(ctx, hashToken(token)); err != nil || got.ID != conn.ID {
		t.Fatalf("the token should identify the connection: %v", err)
	}
	if cmd := svc.RunCommand(token); !strings.Contains(cmd, "PSBX_CONNECTOR_TOKEN="+token) || !strings.Contains(cmd, "PSBX_URL=https://api.example.com") {
		t.Fatalf("docker run: %s", cmd)
	}

	_, err = svc.SetEndpoints(ctx, "t1", "dev", conn.ID, []Endpoint{{"http://db.internal", 5432}})
	wantStatus(t, err, http.StatusBadRequest)
	_, err = svc.SetEndpoints(ctx, "t1", "dev", conn.ID, []Endpoint{{"db.internal", 0}})
	wantStatus(t, err, http.StatusBadRequest)
	_, err = svc.SetEndpoints(ctx, "t2", "dev", conn.ID, []Endpoint{{"db.internal", 5432}})
	wantStatus(t, err, http.StatusNotFound)
	c, err := svc.SetEndpoints(ctx, "t1", "dev", conn.ID, []Endpoint{{"DB.Internal.", 5432}, {"10.0.0.7", 6379}})
	if err != nil || len(c.Endpoints) != 2 {
		t.Fatalf("endpoints: %+v %v", c, err)
	}

	_, err = svc.PutDotenv(ctx, "t1", "dev", "api", "BROKEN")
	wantStatus(t, err, http.StatusBadRequest)
	_, err = svc.PutDotenv(ctx, "t1", "dev", "bad name", "A=1")
	wantStatus(t, err, http.StatusBadRequest)
	x, err := svc.PutDotenv(ctx, "t1", "dev", "api", "DATABASE_URL=postgres://app:secret@db.internal:5432/app\nREDIS_URL=redis://cache.internal:6379\n")
	if err != nil || !reflect.DeepEqual(x.Keys, []string{"DATABASE_URL", "REDIS_URL"}) || x.Source != "dotenv" {
		t.Fatalf("dotenv: %+v %v", x, err)
	}
	var raw []byte
	if err := pool.QueryRow(`SELECT ciphertext FROM env_services WHERE environment_id = $1 AND name = 'api'`, env.ID).Scan(&raw); err != nil || strings.Contains(string(raw), "secret") {
		t.Fatalf("settings should be stored encrypted: %v", err)
	}

	settings, eps, err := svc.ForClaim(ctx, "t1", env.ID)
	if err != nil || settings["api"]["DATABASE_URL"] != "postgres://app:secret@db.internal:5432/app" {
		t.Fatalf("for claim: %v %v", settings, err)
	}
	if !reflect.DeepEqual(eps, []boxes.PrivateEndpoint{{Host: "10.0.0.7", Port: 6379}, {Host: "db.internal", Port: 5432}}) {
		t.Fatalf("endpoints for claim: %v", eps)
	}
	sug, err := svc.SuggestEndpoints(ctx, "t1", "dev")
	if err != nil || !reflect.DeepEqual(sug, []Endpoint{{"cache.internal", 6379}}) {
		t.Fatalf("addresses already listed should not be suggested: %v %v", sug, err)
	}

	views, err := svc.Views(ctx, "t1")
	if err != nil || len(views) != 1 || len(views[0].Connections) != 1 || views[0].Connections[0].Online || len(views[0].Services) != 1 {
		t.Fatalf("views: %+v %v", views, err)
	}

	newToken, err := svc.RotateConnectionToken(ctx, "t1", "dev", conn.ID)
	if err != nil || newToken == token {
		t.Fatalf("rotate: %v", err)
	}
	if _, err := store.ConnectionByTokenHash(ctx, hashToken(token)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the old token should stop working: %v", err)
	}

	if err := svc.DeleteEnvironment(ctx, "t1", "dev"); err != nil {
		t.Fatal(err)
	}
	var n int
	_ = pool.QueryRow(`SELECT count(*) FROM env_connections`).Scan(&n)
	if n != 0 {
		t.Fatalf("deleting an environment should delete its connections, %d left", n)
	}
	_, _, err = svc.ForClaim(ctx, "t1", env.ID)
	wantStatus(t, err, http.StatusConflict)
}

type fakeAWS struct {
	td      *TaskDefinition
	params  map[string]string
	secrets map[string]string
	asked   []string
}

func (f *fakeAWS) Account(_ context.Context, roleARN, externalID, region string) (AWSAccount, error) {
	f.asked = append(f.asked, roleARN+"|"+externalID+"|"+region)
	return f, nil
}
func (f *fakeAWS) Verify(context.Context) error { return nil }
func (f *fakeAWS) ListECSServices(context.Context) ([]ECSService, error) {
	return []ECSService{{Cluster: "dev", Service: "api", TaskDefinition: f.td.ARN}}, nil
}
func (f *fakeAWS) TaskDefinition(_ context.Context, cluster, service string) (*TaskDefinition, error) {
	if cluster != "dev" || service != "api" {
		return nil, errors.New("no such service")
	}
	return f.td, nil
}
func (f *fakeAWS) SSMParameters(_ context.Context, names []string) (map[string]string, error) {
	out := map[string]string{}
	for _, n := range names {
		if v, ok := f.params[n]; ok {
			out[n] = v
		}
	}
	return out, nil
}
func (f *fakeAWS) Secret(_ context.Context, id string) (string, error) {
	v, ok := f.secrets[id]
	if !ok {
		return "", &smithy.GenericAPIError{Code: "AccessDeniedException", Message: "not authorized to perform secretsmanager:GetSecretValue"}
	}
	return v, nil
}

// Import from ECS: environment is copied as is, SSM parameters and Secrets Manager values (including json keys) are resolved,
// and environmentFiles plus anything not found are listed in skipped.
func TestImportECS(t *testing.T) {
	pool := openTestDBs(t, 1)[0]
	ctx := context.Background()
	seedTenant(t, pool, "t1", 1)
	store := NewStore(pool)
	secretARN := "arn:aws:secretsmanager:ap-northeast-1:111122223333:secret:dev/db-AbCdEf"
	aws := &fakeAWS{
		td: &TaskDefinition{ARN: "arn:aws:ecs:ap-northeast-1:111122223333:task-definition/api:42", Containers: []ContainerDef{
			{Name: "log-router", Essential: false},
			{Name: "api", Image: "111122223333.dkr.ecr.ap-northeast-1.amazonaws.com/api:8fc8f9c", Essential: true,
				Environment: map[string]string{"PORT": "8080", "STAGE": "dev"},
				Secrets: map[string]string{"JWT_SECRET": "/dev/api/jwt", "DB_PASSWORD": secretARN + ":password::", "DB_ALL": secretARN, "MISSING": "/dev/api/missing",
					"PROD_ONLY": "arn:aws:secretsmanager:ap-northeast-1:111122223333:secret:prod/db-XyZ123"},
				EnvironmentFiles: []string{"arn:aws:s3:::bucket/dev.env"}},
		}},
		params:  map[string]string{"/dev/api/jwt": "jwt-value"},
		secrets: map[string]string{secretARN: `{"password":"pw","port":5432}`},
	}
	svc := NewService(store, testCipher(t), nil, aws, Config{AWSPrincipal: "arn:aws:iam::123456789012:root"})
	if _, err := svc.CreateEnvironment(ctx, "t1", "dev", ""); err != nil {
		t.Fatal(err)
	}
	_, err := svc.ImportECS(ctx, "t1", "dev", ImportRequest{Region: "ap-northeast-1", Cluster: "dev", Service: "api"})
	wantStatus(t, err, http.StatusBadRequest) // no AWS account connected yet

	_, err = svc.SetAWSRole(ctx, "t1", "not-an-arn", "")
	wantStatus(t, err, http.StatusBadRequest)
	ta, err := svc.SetAWSRole(ctx, "t1", "arn:aws:iam::111122223333:role/ParallelSandboxReadOnly", "ap-northeast-1")
	if err != nil || ta.VerifiedAt == nil || !strings.HasPrefix(ta.ExternalID, "psbx-") {
		t.Fatalf("aws role: %+v %v", ta, err)
	}
	again, _ := svc.awsSetup(ctx, "t1")
	if again.ExternalID != ta.ExternalID {
		t.Fatal("the external ID should stay fixed once generated")
	}

	x, err := svc.ImportECS(ctx, "t1", "dev", ImportRequest{Region: "ap-northeast-1", Cluster: "dev", Service: "api"})
	if err != nil {
		t.Fatal(err)
	}
	if x.Source != "aws-ecs" || x.SourceRef.Container != "api" || x.SourceRef.TaskDefinition != aws.td.ARN || x.SourceRef.Image != "111122223333.dkr.ecr.ap-northeast-1.amazonaws.com/api:8fc8f9c" {
		t.Fatalf("source ref: %+v", x.SourceRef)
	}
	settings, _, err := svc.ForClaim(ctx, "t1", x.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"PORT": "8080", "STAGE": "dev", "JWT_SECRET": "jwt-value", "DB_PASSWORD": "pw", "DB_ALL": `{"password":"pw","port":5432}`}
	if !reflect.DeepEqual(settings["api"], want) {
		t.Fatalf("got %v\nwant %v", settings["api"], want)
	}
	skipped := strings.Join(x.SourceRef.Skipped, "; ")
	if !strings.Contains(skipped, "environmentFile arn:aws:s3:::bucket/dev.env") || !strings.Contains(skipped, "MISSING") || !strings.Contains(skipped, "PROD_ONLY (secret not found or not readable") {
		t.Fatalf("skipped: %s", skipped)
	}
	if last := aws.asked[len(aws.asked)-1]; last != "arn:aws:iam::111122223333:role/ParallelSandboxReadOnly|"+ta.ExternalID+"|ap-northeast-1" {
		t.Fatalf("should use the stored role and external ID: %s", last)
	}

	aws.td.Containers[1].Environment["STAGE"] = "dev2"
	x2, err := svc.Resync(ctx, "t1", "dev", "api")
	if err != nil || x2.SyncedAt.Before(x.SyncedAt) {
		t.Fatalf("resync: %v", err)
	}
	settings, _, _ = svc.ForClaim(ctx, "t1", x.EnvironmentID)
	if settings["api"]["STAGE"] != "dev2" {
		t.Fatalf("resync should read the new task definition: %v", settings["api"])
	}
	if _, err := svc.PutDotenv(ctx, "t1", "dev", "web", "A=1"); err != nil {
		t.Fatal(err)
	}
	_, err = svc.Resync(ctx, "t1", "dev", "web")
	wantStatus(t, err, http.StatusBadRequest)
}
