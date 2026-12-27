package boxes

import (
	"context"
	"fmt"
	"net/http"
	"time"
)

// aws_identity.go — the first step for a box to get temporary AWS credentials: control signs a short-lived identity token (OIDC),
// and boxd exchanges it with STS itself (AssumeRoleWithWebIdentity). The credentials never pass through control.

type BoxAWSIdentity struct {
	RoleARN   string    `json:"roleArn"`
	Region    string    `json:"region"`
	Subject   string    `json:"subject"`
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
}

// AWSIdentity is for boxd: it signs only if the environment this box is attached to has a role enabled.
func (s *Service) AWSIdentity(ctx context.Context, b *Box) (*BoxAWSIdentity, error) {
	if s.oidc == nil || s.environments == nil || b.EnvironmentID == "" {
		return nil, userErr(http.StatusNotFound, "this box has no AWS role")
	}
	roleARN, region, err := s.environments.AWSRole(ctx, b.TenantID, b.EnvironmentID)
	if err != nil {
		return nil, err
	}
	if roleARN == "" {
		return nil, userErr(http.StatusNotFound, "this box has no AWS role")
	}
	name := s.environments.Name(ctx, b.TenantID, b.EnvironmentID)
	if name == "" {
		return nil, userErr(http.StatusConflict, "the environment this box was started with no longer exists")
	}
	subject := fmt.Sprintf("tenant:%s:env:%s", b.TenantID, name)
	token, exp, err := s.oidc.Mint(ctx, subject, b.ID)
	if err != nil {
		return nil, err
	}
	return &BoxAWSIdentity{RoleARN: roleARN, Region: region, Subject: subject, Token: token, ExpiresAt: exp}, nil
}
