package service

import (
	"testing"
	"time"

	"github.com/mhsanaei/3x-ui/v2/database"
	"github.com/mhsanaei/3x-ui/v2/database/model"
)

func TestApiTokenCreateAuthenticateAndManage(t *testing.T) {
	_ = newAccountsDB(t)
	db := database.GetDB()
	owner := &model.User{Username: "admin", Password: "x", Enable: true, IsSuperAdmin: true}
	if err := db.Create(owner).Error; err != nil {
		t.Fatalf("create owner: %v", err)
	}
	svc := &ApiTokenService{}

	created, err := svc.Create(owner.Id, "MirzaBot", nil)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.Token == "" || created.Prefix == "" || created.Last4 == "" {
		t.Fatalf("created token missing fields: %+v", created)
	}

	var stored model.ApiToken
	if err := db.First(&stored, created.Id).Error; err != nil {
		t.Fatalf("load stored: %v", err)
	}
	if stored.TokenHash == created.Token || stored.TokenHash == "" {
		t.Fatalf("token hash must be stored, not plaintext")
	}

	user, err := svc.Authenticate(created.Token)
	if err != nil {
		t.Fatalf("Authenticate: %v", err)
	}
	if user.Id != owner.Id {
		t.Fatalf("authenticated user = %d, want %d", user.Id, owner.Id)
	}

	list, err := svc.List(owner.Id, true)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].Id != created.Id {
		t.Fatalf("unexpected list: %+v", list)
	}

	if err := svc.SetEnabled(owner.Id, created.Id, true, false); err != nil {
		t.Fatalf("SetEnabled: %v", err)
	}
	if _, err := svc.Authenticate(created.Token); err == nil {
		t.Fatalf("disabled token must not authenticate")
	}
	if err := svc.SetEnabled(owner.Id, created.Id, true, true); err != nil {
		t.Fatalf("re-enable: %v", err)
	}

	expired := time.Now().Add(-time.Hour)
	exp, err := svc.Create(owner.Id, "Expired", &expired)
	if err == nil {
		// creation should reject past expiry
		_ = exp
		t.Fatalf("expected past expiry error")
	}
	future := time.Now().Add(24 * time.Hour)
	exp2, err := svc.Create(owner.Id, "Soon", &future)
	if err != nil {
		t.Fatalf("Create future expiry: %v", err)
	}
	if _, err := svc.Authenticate(exp2.Token); err != nil {
		t.Fatalf("future token should auth: %v", err)
	}

	owner.Enable = false
	if err := db.Save(owner).Error; err != nil {
		t.Fatalf("disable owner: %v", err)
	}
	if _, err := svc.Authenticate(exp2.Token); err == nil {
		t.Fatalf("disabled owner must not authenticate")
	}

	owner.Enable = true
	if err := db.Save(owner).Error; err != nil {
		t.Fatalf("re-enable owner: %v", err)
	}
	if err := svc.Delete(owner.Id, created.Id, true); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := svc.Authenticate(created.Token); err == nil {
		t.Fatalf("deleted token must not authenticate")
	}
}
