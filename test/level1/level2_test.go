//go:build level1 && level2

package level1

import (
	"bytes"
	"crypto/sha256"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
)

const s3Endpoint = "http://rustfs:9000"

// init makes every test in this package keep encrypted state in S3, in one bucket per project.
func init() {
	if err := os.Setenv("TF_ENCRYPTION", encryption("fake-passphrase-for-tests")); err != nil {
		panic(err)
	}
	createState = createBucket
	copyState = copyBucket
}

var baseStates = []string{
	"infrastructure/app/api/terraform.tfstate",
	"infrastructure/app/web/terraform.tfstate",
	"infrastructure/database/terraform.tfstate",
	"infrastructure/dns/terraform.tfstate",
	"infrastructure/network/terraform.tfstate",
	"infrastructure/secrets/terraform.tfstate",
	"infrastructure/standalone/terraform.tfstate",
}

func TestStoredStateIsEncrypted(t *testing.T) {
	t.Parallel()
	keys, err := listBucket(base)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(keys, baseStates) {
		t.Fatalf("the bucket holds %v, want %v", keys, baseStates)
	}
	for _, key := range keys {
		stored, err := s3("GET", bucket(base)+"/"+key)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(stored, []byte(`"encrypted_data"`)) {
			t.Errorf("%s has no encrypted data", key)
		}
		for _, plain := range []string{`"resources"`, `"outputs"`, marker} {
			if bytes.Contains(stored, []byte(plain)) {
				t.Errorf("%s contains %s in plain text", key, plain)
			}
		}
	}

	// The marker is only missing above because of the encryption: it is there once decrypted.
	pull := exec.Command("terragrunt", "state", "pull")
	pull.Dir = filepath.Join(base, "infrastructure/secrets")
	decrypted, err := pull.Output()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(decrypted, []byte(marker)) {
		t.Error("the decrypted state of secrets lacks the marker")
	}
}

// The real output values must reach the units that use them. A plan with mock values would also succeed.
func TestDependentsReceiveOutputsFromEncryptedState(t *testing.T) {
	t.Parallel()
	variables := filepath.Join(t.TempDir(), "variables")
	runPlan(t, appliedProject(t), append(tamper(t, `
		for unit in database app/api app/web dns; do
			jq --raw-output --arg unit "$unit" '.variables | to_entries[]
				| select(.key | IN("network_name", "network_cidr", "database_host", "target"))
				| "\($unit) \(.key)=\(.value.value)"' "$json/$unit/tfplan.json"
		done >"$VARIABLES"
	`), "VARIABLES="+variables)...)
	got, err := os.ReadFile(variables)
	if err != nil {
		t.Fatal(err)
	}

	output := func(unit, name string) string {
		t.Helper()
		command := exec.Command("terragrunt", "output", "-raw", name)
		command.Dir = filepath.Join(base, "infrastructure", unit)
		value, err := command.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(value)
	}
	host := output("database", "host")
	want := "database network_cidr=" + output("network", "cidr") + "\n" +
		"database network_name=" + output("network", "name") + "\n" +
		"app/api database_host=" + host + "\n" +
		"app/web database_host=" + host + "\n" +
		"dns target=web.example.invalid\n"
	if string(got) != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

// Units without dependencies can't read their state, so they fail. The rest depend on one of those.
func TestUnusablePassphrase(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, encryption string }{
		{"wrong", encryption("another-fake-passphrase")},
		{"empty", encryption("")},
		{"no encryption settings", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			checkPlan(t, appliedProject(t), 1, `
UNIT        STATUS   CREATE  UPDATE  REPLACE  DESTROY  IMPORT  FORGET  MOVE  OUTPUT  PROVISIONAL
app/api     blocked  -       -       -        -        -       -       -     -       no
app/web     blocked  -       -       -        -        -       -       -     -       no
database    blocked  -       -       -        -        -       -       -     -       no
dns         blocked  -       -       -        -        -       -       -     -       no
network     failed   -       -       -        -        -       -       -     -       no
secrets     failed   -       -       -        -        -       -       -     -       no
standalone  failed   -       -       -        -        -       -       -     -       no

Risk: high
`, "TF_ENCRYPTION="+test.encryption)
		})
	}
}

// encryption returns a TF_ENCRYPTION value that encrypts state and saved plans, and refuses unencrypted ones.
func encryption(passphrase string) string {
	return fmt.Sprintf(`
key_provider "pbkdf2" "passphrase" {
  passphrase = %q
  iterations = 200000 # The minimum, because deriving keys takes most of the test's time.
}
method "aes_gcm" "passphrase" {
  keys = key_provider.pbkdf2.passphrase
}
state {
  method   = method.aes_gcm.passphrase
  enforced = true
}
plan {
  method   = method.aes_gcm.passphrase
  enforced = true
}
`, passphrase)
}

// marker is the sensitive value in the secrets unit.
const marker = "FAKE-SENSITIVE-MARKER-DO-NOT-PUBLISH"

// bucket returns the name of a project's bucket.
func bucket(project string) string {
	return fmt.Sprintf("gruntled-test-%.8x", sha256.Sum256([]byte(project)))
}

// createBucket creates a project's bucket and makes the project keep its state there.
func createBucket(project string) error {
	if _, err := s3("PUT", bucket(project)); err != nil {
		return err
	}
	file := filepath.Join(project, "backend.hcl")
	config := fmt.Sprintf("locals {\n  type = \"s3\"\n  s3_endpoint = %q\n  s3_bucket = %q\n}\n", s3Endpoint, bucket(project))
	return os.WriteFile(file, []byte(config), 0o644)
}

func copyBucket(from, to string) error {
	keys, err := listBucket(from)
	if err != nil {
		return err
	}
	for _, key := range keys {
		source := "x-amz-copy-source: /" + bucket(from) + "/" + key
		if _, err := s3("PUT", bucket(to)+"/"+key, "--header", source); err != nil {
			return err
		}
	}
	return nil
}

// listBucket returns the sorted keys of the objects in a project's bucket.
func listBucket(project string) ([]string, error) {
	data, err := s3("GET", bucket(project))
	if err != nil {
		return nil, err
	}
	var list struct {
		Keys []string `xml:"Contents>Key"`
	}
	if err := xml.Unmarshal(data, &list); err != nil {
		return nil, err
	}
	return list.Keys, nil
}

// s3 sends a request and returns the response body. It retries, because RustFS may still be starting.
func s3(method, path string, args ...string) ([]byte, error) {
	args = append(args, "--silent", "--show-error", "--fail", "--retry", "30", "--retry-delay", "1",
		"--retry-all-errors", "--aws-sigv4", "aws:amz:us-east-1:s3",
		"--user", os.Getenv("AWS_ACCESS_KEY_ID")+":"+os.Getenv("AWS_SECRET_ACCESS_KEY"),
		"--request", method, s3Endpoint+"/"+path)
	var stderr bytes.Buffer
	curl := exec.Command("curl", args...)
	curl.Stderr = &stderr
	body, err := curl.Output()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w\n%s", method, path, err, &stderr)
	}
	return body, nil
}
