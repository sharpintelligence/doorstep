package store_test

import (
	"testing"

	"github.com/sharpintelligence/doorstep/internal/core"
)

func TestPromotedDeploymentHasNoImage(t *testing.T) {
	t.Parallel()

	st, databaseURL := openMigrated(t)
	d := newDeployment("ntfy")
	d.Commit.Repository = "acme/homelab"
	d.Image = core.ImageRef{}
	created, err := st.CreateDeployment(t.Context(), d, 0)
	if err != nil {
		t.Fatalf("CreateDeployment: %v", err)
	}
	got, err := st.GetDeployment(t.Context(), created.ID)
	if err != nil {
		t.Fatalf("GetDeployment: %v", err)
	}
	if !got.Promoted() {
		t.Errorf("deployment image = %+v, want none", got.Image)
	}

	conn := connectRaw(t, databaseURL)
	for name, update := range map[string]string{
		"tag without repository": `UPDATE deployments SET image_tag = 'abc' WHERE id = $1`,
		"blank repository":       `UPDATE deployments SET image_repository = ' ', image_tag = 'abc' WHERE id = $1`,
		"blank tag":              `UPDATE deployments SET image_repository = 'ghcr.io/acme/ntfy', image_tag = ' ' WHERE id = $1`,
	} {
		if _, err := conn.Exec(t.Context(), update, int64(created.ID)); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
