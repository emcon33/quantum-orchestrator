package adapter

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/braket"
	brakettypes "github.com/aws/aws-sdk-go-v2/service/braket/types"
)

func init() {
	Register("aws-braket", func(creds map[string]string) (Provider, error) {
		return NewBraketAdapter(creds)
	})
}

// BraketAdapter implements Provider for Amazon Braket.
type BraketAdapter struct {
	client  *braket.Client
	region  string
	project string
}

// NewBraketAdapter creates a BraketAdapter from credentials.
// Expects creds keys: "region" (optional, default us-east-1), "project" (optional).
func NewBraketAdapter(creds map[string]string) (*BraketAdapter, error) {
	region := creds["region"]
	if region == "" {
		region = "us-east-1"
	}

	cfg, err := config.LoadDefaultConfig(context.TODO(), config.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("braket: load AWS config: %w", err)
	}

	client := braket.NewFromConfig(cfg)

	return &BraketAdapter{
		client:  client,
		region:  region,
		project: creds["project"],
	}, nil
}

func (a *BraketAdapter) Name() string { return "aws-braket" }

func (a *BraketAdapter) SubmitJob(ctx context.Context, spec JobSpec) (*JobHandle, error) {
	// Build the Braket IR action. OpenQASM 3 is "amazon-braket-circuit-asl".
	action := map[string]any{
		"ir":     spec.Circuit,
		"irType": "amazon-braket-circuit-asl",
	}
	if len(spec.Parameters) > 0 {
		action["inputParameters"] = spec.Parameters
	}
	actionJSON, err := json.Marshal(action)
	if err != nil {
		return nil, fmt.Errorf("braket: encode action: %w", err)
	}

	input := &braket.CreateQuantumTaskInput{
		Action:            aws.String(string(actionJSON)),
		ClientToken:       aws.String(clientToken()),
		DeviceArn:         aws.String(a.deviceARN(spec.DeviceID)),
		Shots:             aws.Int64(int64(spec.Shots)),
		OutputS3Bucket:    aws.String(spec.ResultBucket),
		OutputS3KeyPrefix: aws.String("quantum-orchestrator"),
	}

	output, err := a.client.CreateQuantumTask(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("braket: create quantum task: %w", err)
	}

	arn := ""
	if output.QuantumTaskArn != nil {
		arn = *output.QuantumTaskArn
	}
	return &JobHandle{
		ProviderJobID: arn,
		ResourceID:    arn,
		Provider:      a.Name(),
	}, nil
}

func (a *BraketAdapter) GetStatus(ctx context.Context, handle *JobHandle) (*JobStatus, error) {
	output, err := a.client.GetQuantumTask(ctx, &braket.GetQuantumTaskInput{
		QuantumTaskArn: aws.String(handle.ProviderJobID),
	})
	if err != nil {
		return nil, fmt.Errorf("braket: get task status: %w", err)
	}

	return &JobStatus{
		Phase:   mapBraketStatus(output.Status),
		Message: fmt.Sprintf("braket task %s", output.Status),
	}, nil
}

func (a *BraketAdapter) CancelJob(ctx context.Context, handle *JobHandle) error {
	_, err := a.client.CancelQuantumTask(ctx, &braket.CancelQuantumTaskInput{
		ClientToken:    aws.String(clientToken()),
		QuantumTaskArn: aws.String(handle.ProviderJobID),
	})
	if err != nil {
		return fmt.Errorf("braket: cancel task: %w", err)
	}
	return nil
}

func (a *BraketAdapter) GetResults(ctx context.Context, handle *JobHandle) (*Results, error) {
	// In production, read the counts from S3 (OutputS3Bucket/OutputS3Directory)
	// and parse them. For now, return an empty placeholder.
	return &Results{
		Counts:        map[string]int{},
		ShotsExecuted: 0,
	}, nil
}

func (a *BraketAdapter) ListDevices(ctx context.Context) ([]Device, error) {
	output, err := a.client.SearchDevices(ctx, &braket.SearchDevicesInput{})
	if err != nil {
		return nil, fmt.Errorf("braket: list devices: %w", err)
	}

	devices := make([]Device, 0, len(output.Devices))
	for _, d := range output.Devices {
		devices = append(devices, Device{
			ID:        valueOrEmpty(d.DeviceArn),
			Name:      valueOrEmpty(d.DeviceName),
			Provider:  a.Name(),
			Simulator: d.DeviceType == brakettypes.DeviceTypeSimulator,
			Available: d.DeviceStatus == brakettypes.DeviceStatusOnline,
		})
	}
	return devices, nil
}

func (a *BraketAdapter) HealthCheck(ctx context.Context) error {
	_, err := a.client.GetDevice(ctx, &braket.GetDeviceInput{
		DeviceArn: aws.String("arn:aws:braket:" + a.region + ":000000000000:device/quantum-simulator/SV1"),
	})
	return err
}

// --- helpers ---

func (a *BraketAdapter) deviceARN(deviceID string) string {
	// Simplified: in production, resolve via SearchDevices or a QPUBackend CRD.
	return "arn:aws:braket:" + a.region + ":000000000000:device/" + deviceID
}

func mapBraketStatus(s brakettypes.QuantumTaskStatus) JobPhase {
	switch s {
	case brakettypes.QuantumTaskStatusCreated, brakettypes.QuantumTaskStatusQueued:
		return PhaseQueued
	case brakettypes.QuantumTaskStatusRunning:
		return PhaseRunning
	case brakettypes.QuantumTaskStatusCompleted:
		return PhaseCompleted
	case brakettypes.QuantumTaskStatusFailed,
		brakettypes.QuantumTaskStatusCancelled,
		brakettypes.QuantumTaskStatusCancelling:
		return PhaseFailed
	default:
		return PhasePending
	}
}

func valueOrEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func clientToken() string {
	return fmt.Sprintf("quantum-orchestrator-%d", time.Now().UnixNano())
}
