package store

import (
	"errors"
	"reflect"
	"testing"
)

func TestLocalCredentialRestore(t *testing.T) {
	src, dst := testStore(t), testStore(t)
	ctx := t.Context()
	_, err := src.Pool.Exec(ctx, src.authSQL(`
 INSERT INTO auth.pilot_accounts(subject,email,username,password_salt,password_hash,password_version,totp_secret,last_totp_step,invitation_verified_at)
 VALUES ('id','local@example.test','local',repeat('s',16)::bytea,repeat('h',32)::bytea,1,'seed',42,now());
 INSERT INTO auth.pilot_passkeys(credential_id,subject,credential,label) VALUES ('key','id','{}','test');
 INSERT INTO auth.pilot_recovery_codes VALUES ('id',repeat('a',64));
 INSERT INTO auth.pilot_sessions(token_hash,subject,csrf,expires_at) VALUES ('session','id','csrf',now()+interval '1 hour');`))
	if err != nil {
		t.Fatal(err)
	}
	data, err := src.ExportCredentials(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = dst.ImportCredentials(ctx, data, nil); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("output failure")
	if err = dst.ImportCredentials(ctx, data, func() error { return failure }); !errors.Is(err, failure) {
		t.Fatal("expected key write failure and rollback", err)
	}
	publish := func() error { return nil }
	if err = dst.ImportCredentials(ctx, data, publish); err != nil {
		t.Fatal(err)
	}
	restored, err := dst.ExportCredentials(ctx)
	if err != nil || !reflect.DeepEqual(data, restored) {
		t.Fatal("credentials changed", err)
	}
	var count int
	if err = dst.Pool.QueryRow(ctx, dst.authSQL("SELECT count(*) FROM auth.pilot_sessions")).Scan(&count); err != nil || count != 0 {
		t.Fatal("session restored", err)
	}
	if dst.ImportCredentials(ctx, data, publish) == nil {
		t.Fatal("occupied target accepted")
	}
}
