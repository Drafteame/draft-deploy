package secrets

import (
	"context"
	"errors"
	"reflect"
	"testing"

	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager/types"
)

type fakeSecretsManager struct {
	getOut    *secretsmanager.GetSecretValueOutput
	getErr    error
	createErr error
	putErr    error
	written   string
}

func (f *fakeSecretsManager) GetSecretValue(context.Context, *secretsmanager.GetSecretValueInput, ...func(*secretsmanager.Options)) (*secretsmanager.GetSecretValueOutput, error) {
	return f.getOut, f.getErr
}

func (f *fakeSecretsManager) CreateSecret(_ context.Context, in *secretsmanager.CreateSecretInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.CreateSecretOutput, error) {
	f.written = awssdk.ToString(in.SecretString)
	return &secretsmanager.CreateSecretOutput{}, f.createErr
}

func (f *fakeSecretsManager) PutSecretValue(_ context.Context, in *secretsmanager.PutSecretValueInput, _ ...func(*secretsmanager.Options)) (*secretsmanager.PutSecretValueOutput, error) {
	if f.putErr != nil {
		return nil, f.putErr
	}
	f.written = awssdk.ToString(in.SecretString)
	return &secretsmanager.PutSecretValueOutput{VersionId: awssdk.String("v2")}, nil
}

func TestAWSSecretsManagerGet(t *testing.T) {
	denied := errors.New("AccessDeniedException")
	tests := []struct {
		name    string
		client  *fakeSecretsManager
		want    Secret
		wantErr error
	}{
		{
			name:   "reads the values and version",
			client: &fakeSecretsManager{getOut: &secretsmanager.GetSecretValueOutput{SecretString: awssdk.String(`{"A":"1"}`), VersionId: awssdk.String("v1")}},
			want:   Secret{Values: map[string]any{"A": "1"}, Version: "v1"},
		},
		{
			name:    "maps ResourceNotFoundException to ErrNotFound",
			client:  &fakeSecretsManager{getErr: &types.ResourceNotFoundException{}},
			wantErr: ErrNotFound,
		},
		{
			name:    "returns other errors",
			client:  &fakeSecretsManager{getErr: denied},
			wantErr: denied,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := (&AWSSecretsManager{client: tt.client}).Get(context.Background(), "bets")
			if !errors.Is(err, tt.wantErr) || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("Get() = %+v, %v, want %+v, %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestAWSSecretsManagerGetRejectsNonObjects(t *testing.T) {
	for _, value := range []string{`not json`, `["A"]`, `{"A":"1"} {}`} {
		client := &fakeSecretsManager{getOut: &secretsmanager.GetSecretValueOutput{SecretString: awssdk.String(value)}}
		if _, err := (&AWSSecretsManager{client: client}).Get(context.Background(), "bets"); err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("Get() of %q = %v, want a merge error", value, err)
		}
	}
}

func TestAWSSecretsManagerCreate(t *testing.T) {
	client := &fakeSecretsManager{}
	if err := (&AWSSecretsManager{client: client}).Create(context.Background(), "bets", map[string]any{"URL": "a?b=1&c=2"}); err != nil {
		t.Fatal(err)
	}
	if want := `{"URL":"a?b=1&c=2"}`; client.written != want {
		t.Fatalf("written = %s, want %s", client.written, want)
	}

	exists := &fakeSecretsManager{createErr: &types.ResourceExistsException{}}
	if err := (&AWSSecretsManager{client: exists}).Create(context.Background(), "bets", map[string]any{}); !errors.Is(err, ErrExists) {
		t.Fatalf("Create() of an existing secret = %v, want ErrExists", err)
	}
}

func TestAWSSecretsManagerPutReturnsVersion(t *testing.T) {
	client := &fakeSecretsManager{}
	version, err := (&AWSSecretsManager{client: client}).Put(context.Background(), "bets", map[string]any{"A": "1"})
	if err != nil || version != "v2" || client.written != `{"A":"1"}` {
		t.Fatalf("Put() = %q, %v, written %s", version, err, client.written)
	}

	denied := errors.New("AccessDeniedException")
	if _, err := (&AWSSecretsManager{client: &fakeSecretsManager{putErr: denied}}).Put(context.Background(), "bets", nil); !errors.Is(err, denied) {
		t.Fatalf("Put() = %v, want %v", err, denied)
	}
}
