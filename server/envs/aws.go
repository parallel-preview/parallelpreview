package envs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
)

// AWSConnector reads ECS service settings in the customer's AWS account through a read-only role they granted. Tests use a fake.
type AWSConnector interface {
	// Account assumes roleARN (the trust policy requires externalID) in region and returns a usable client.
	Account(ctx context.Context, roleARN, externalID, region string) (AWSAccount, error)
}

type AWSAccount interface {
	Verify(ctx context.Context) error
	ListECSServices(ctx context.Context) ([]ECSService, error)
	TaskDefinition(ctx context.Context, cluster, service string) (*TaskDefinition, error)
	SSMParameters(ctx context.Context, names []string) (map[string]string, error)
	Secret(ctx context.Context, id string) (string, error)
}

type ECSService struct {
	Cluster        string `json:"cluster"`
	Service        string `json:"service"`
	TaskDefinition string `json:"taskDefinition"`
}

type TaskDefinition struct {
	ARN        string
	Containers []ContainerDef
}

type ContainerDef struct {
	Name             string
	Image            string
	Essential        bool
	Environment      map[string]string
	Secrets          map[string]string // name → valueFrom (SSM parameter or Secrets Manager ARN)
	EnvironmentFiles []string
}

// ---- Real AWS ----

type awsConnector struct{ base aws.Config }

// NewAWSConnector assumes the customer's role using control's own AWS identity (its task role).
func NewAWSConnector(base aws.Config) AWSConnector { return &awsConnector{base: base} }

func (c *awsConnector) Account(ctx context.Context, roleARN, externalID, region string) (AWSAccount, error) {
	if region == "" {
		return nil, errors.New("region is required")
	}
	cfg := c.base.Copy()
	cfg.Region = region
	prov := stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), roleARN, func(o *stscreds.AssumeRoleOptions) {
		o.ExternalID = aws.String(externalID)
		o.RoleSessionName = "parallelsandbox"
	})
	cfg.Credentials = aws.NewCredentialsCache(prov)
	return &awsAccount{cfg: cfg}, nil
}

type awsAccount struct{ cfg aws.Config }

func (a *awsAccount) Verify(ctx context.Context) error {
	_, err := sts.NewFromConfig(a.cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	return err
}

func (a *awsAccount) ListECSServices(ctx context.Context) ([]ECSService, error) {
	cli := ecs.NewFromConfig(a.cfg)
	var clusters []string
	for p := ecs.NewListClustersPaginator(cli, &ecs.ListClustersInput{}); p.HasMorePages(); {
		out, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		clusters = append(clusters, out.ClusterArns...)
	}
	var result []ECSService
	for _, cl := range clusters {
		var arns []string
		for p := ecs.NewListServicesPaginator(cli, &ecs.ListServicesInput{Cluster: aws.String(cl)}); p.HasMorePages(); {
			out, err := p.NextPage(ctx)
			if err != nil {
				return nil, err
			}
			arns = append(arns, out.ServiceArns...)
		}
		for i := 0; i < len(arns); i += 10 {
			chunk := arns[i:min(i+10, len(arns))]
			out, err := cli.DescribeServices(ctx, &ecs.DescribeServicesInput{Cluster: aws.String(cl), Services: chunk})
			if err != nil {
				return nil, err
			}
			for _, s := range out.Services {
				result = append(result, ECSService{Cluster: shortName(cl), Service: aws.ToString(s.ServiceName), TaskDefinition: aws.ToString(s.TaskDefinition)})
			}
		}
	}
	return result, nil
}

func (a *awsAccount) TaskDefinition(ctx context.Context, cluster, service string) (*TaskDefinition, error) {
	cli := ecs.NewFromConfig(a.cfg)
	svc, err := cli.DescribeServices(ctx, &ecs.DescribeServicesInput{Cluster: aws.String(cluster), Services: []string{service}})
	if err != nil {
		return nil, err
	}
	if len(svc.Services) == 0 {
		return nil, fmt.Errorf("ECS service %s/%s not found", cluster, service)
	}
	td, err := cli.DescribeTaskDefinition(ctx, &ecs.DescribeTaskDefinitionInput{TaskDefinition: svc.Services[0].TaskDefinition})
	if err != nil {
		return nil, err
	}
	out := &TaskDefinition{ARN: aws.ToString(td.TaskDefinition.TaskDefinitionArn)}
	for _, c := range td.TaskDefinition.ContainerDefinitions {
		cd := ContainerDef{Name: aws.ToString(c.Name), Image: aws.ToString(c.Image), Essential: c.Essential == nil || *c.Essential, Environment: map[string]string{}, Secrets: map[string]string{}}
		for _, kv := range c.Environment {
			cd.Environment[aws.ToString(kv.Name)] = aws.ToString(kv.Value)
		}
		for _, s := range c.Secrets {
			cd.Secrets[aws.ToString(s.Name)] = aws.ToString(s.ValueFrom)
		}
		for _, f := range c.EnvironmentFiles {
			cd.EnvironmentFiles = append(cd.EnvironmentFiles, aws.ToString(f.Value))
		}
		out.Containers = append(out.Containers, cd)
	}
	return out, nil
}

// SSMParameters returns the values it can read; ones it can't (missing, or the role may read only some parameters) are left out.
// GetParameters fails the whole batch with AccessDenied if any one name is denied, so it falls back to reading one at a time.
func (a *awsAccount) SSMParameters(ctx context.Context, names []string) (map[string]string, error) {
	cli := ssm.NewFromConfig(a.cfg)
	out := map[string]string{}
	get := func(chunk []string) error {
		res, err := cli.GetParameters(ctx, &ssm.GetParametersInput{Names: chunk, WithDecryption: aws.Bool(true)})
		if err != nil {
			return err
		}
		for _, p := range res.Parameters {
			out[aws.ToString(p.Name)] = aws.ToString(p.Value)
			out[aws.ToString(p.ARN)] = aws.ToString(p.Value)
		}
		return nil
	}
	for i := 0; i < len(names); i += 10 {
		chunk := names[i:min(i+10, len(names))]
		err := get(chunk)
		if err == nil {
			continue
		}
		if !isAccessDenied(err) {
			return nil, err
		}
		for _, name := range chunk {
			if err := get([]string{name}); err != nil && !isAccessDenied(err) {
				return nil, err
			}
		}
	}
	return out, nil
}

func isAccessDenied(err error) bool {
	var ae smithy.APIError
	return errors.As(err, &ae) && (ae.ErrorCode() == "AccessDeniedException" || ae.ErrorCode() == "AccessDenied")
}

func isNotFound(err error) bool {
	var ae smithy.APIError
	return errors.As(err, &ae) && ae.ErrorCode() == "ResourceNotFoundException"
}

func (a *awsAccount) Secret(ctx context.Context, id string) (string, error) {
	res, err := secretsmanager.NewFromConfig(a.cfg).GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: aws.String(id)})
	if err != nil {
		return "", err
	}
	return aws.ToString(res.SecretString), nil
}

func shortName(arn string) string {
	if i := strings.LastIndex(arn, "/"); i >= 0 {
		return arn[i+1:]
	}
	return arn
}

// ---- Import ----

// ResolveContainer turns one container's environment and secrets in a task definition into a full set of environment variables.
// A secret's valueFrom is an SSM parameter (name or ARN) or a Secrets Manager ARN (optionally with :json-key:version-stage:version-id).
// environmentFiles live in S3 and aren't read yet; they go into skipped so the customer is told plainly.
func ResolveContainer(ctx context.Context, acct AWSAccount, c ContainerDef) (map[string]string, []string, error) {
	vars := map[string]string{}
	for k, v := range c.Environment {
		vars[k] = v
	}
	var skipped []string
	for _, f := range c.EnvironmentFiles {
		skipped = append(skipped, "environmentFile "+f)
	}
	var ssmNames []string
	for _, from := range c.Secrets {
		if !strings.HasPrefix(from, "arn:aws:secretsmanager:") {
			ssmNames = append(ssmNames, from)
		}
	}
	params := map[string]string{}
	if len(ssmNames) > 0 {
		p, err := acct.SSMParameters(ctx, ssmNames)
		if err != nil {
			return nil, nil, fmt.Errorf("read SSM parameters: %w", err)
		}
		params = p
	}
	secretCache := map[string]string{}
	for name, from := range c.Secrets {
		if !strings.HasPrefix(from, "arn:aws:secretsmanager:") {
			v, ok := params[from]
			if !ok {
				skipped = append(skipped, name+" (SSM parameter not found or not readable by the role: "+from+")")
				continue
			}
			vars[name] = v
			continue
		}
		id, jsonKey := splitSecretARN(from)
		raw, ok := secretCache[id]
		if !ok {
			v, err := acct.Secret(ctx, id)
			if isAccessDenied(err) || isNotFound(err) {
				skipped = append(skipped, name+" (secret not found or not readable by the role: "+id+")")
				continue
			}
			if err != nil {
				return nil, nil, fmt.Errorf("read secret %s: %w", id, err)
			}
			secretCache[id], raw = v, v
		}
		if jsonKey == "" {
			vars[name] = raw
			continue
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(raw), &obj); err != nil {
			skipped = append(skipped, name+" (secret is not JSON, cannot pick key "+jsonKey+")")
			continue
		}
		v, ok := obj[jsonKey]
		if !ok {
			skipped = append(skipped, name+" (key "+jsonKey+" not in secret)")
			continue
		}
		switch x := v.(type) {
		case string:
			vars[name] = x
		default:
			b, _ := json.Marshal(x)
			vars[name] = string(b)
		}
	}
	return vars, skipped, nil
}

// splitSecretARN splits arn:aws:secretsmanager:region:acct:secret:name-XXXXXX[:json-key[:stage[:version]]] into the secret id and json-key.
func splitSecretARN(from string) (id, jsonKey string) {
	parts := strings.Split(from, ":")
	if len(parts) <= 7 {
		return from, ""
	}
	return strings.Join(parts[:7], ":"), parts[7]
}
