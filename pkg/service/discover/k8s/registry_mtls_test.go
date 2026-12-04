package k8s

import (
	"context"
	"testing"

	"github.com/rushteam/beauty/pkg/security/mtls"
)

func TestFind_MTLSAnnotationsPromotedToMetadata(t *testing.T) {
	svc := testService("default", "payment")
	svc.Annotations = map[string]string{
		mtls.MetaMode:     mtls.ModeMTLS,
		mtls.MetaIdentity: "spiffe://prod.example.com/ns/default/sa/payment",
		"other":           "x",
	}
	r, _ := newCountingRegistry("default", svc, testSlice("default", "payment", "payment-a", 8443, "10.0.0.1"))

	got, err := r.Find(context.Background(), "payment")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 instance, got %d", len(got))
	}
	md := got[0].Metadata
	if md[mtls.MetaMode] != mtls.ModeMTLS || md[mtls.MetaIdentity] != "spiffe://prod.example.com/ns/default/sa/payment" {
		t.Fatalf("mTLS annotations should be promoted, metadata=%v", md)
	}
	if _, ok := md["other"]; ok {
		t.Fatal("unrelated annotations must stay under the annotation. prefix")
	}
	if md["annotation.other"] != "x" {
		t.Fatalf("annotation prefix mapping should be kept, metadata=%v", md)
	}
}
