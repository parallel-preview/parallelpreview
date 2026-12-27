package box

import "testing"

// Secrets can be added to a running box, so a key obtained after claim does not have to be synced in as a file that stays in /work.
func TestBoxTakesSecretsWhileRunning(t *testing.T) {
	b := newTestBox(t).box
	names, err := b.AddSecrets(map[string]string{"COINGECKO_KEY": "abc"})
	if err != nil {
		t.Fatalf("add secrets: %v", err)
	}
	if len(names) != 1 || names[0] != "COINGECKO_KEY" {
		t.Fatalf("returned names = %v", names)
	}
	found := false
	for _, kv := range b.execEnv() {
		if kv == "COINGECKO_KEY=abc" {
			found = true
		}
	}
	if !found {
		t.Fatal("an added secret must appear in the environment of later commands")
	}
}

func TestBoxRejectsASecretNameThatIsNotAnEnvVar(t *testing.T) {
	b := newTestBox(t).box
	if _, err := b.AddSecrets(map[string]string{"not-a-var": "x"}); err == nil {
		t.Fatal("an invalid name must be refused")
	}
}
