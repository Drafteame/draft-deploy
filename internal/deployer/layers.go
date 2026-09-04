package deployer

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/lambda/types"

	"github.com/Drafteame/draft-deploy/internal/pkg/log"
)

const otelConfigLayerPrefix = "otel-collector-config-"

func (d *Deployer) EnsureOtelConfigLayer(ctx context.Context, otelConfigDir, stage, architecture string, keepVersions int) (string, error) {
	layerName := otelConfigLayerPrefix + stage

	zipData, contentHash, err := packageLayerDir(otelConfigDir)
	if err != nil {
		return "", fmt.Errorf("packaging layer: %w", err)
	}

	existing, err := d.getLatestLayerVersion(ctx, layerName)
	if err != nil {
		return "", err
	}

	if existing != nil && aws.ToString(existing.Description) == contentHash {
		arn := aws.ToString(existing.LayerVersionArn)
		log.Infof("OTel config layer %s unchanged (version %d), skipping", layerName, existing.Version)
		return arn, nil
	}

	arch := archFromString(architecture)

	log.Infof("Publishing new version of layer %s...", layerName)

	output, err := d.lambda.PublishLayerVersion(ctx, &lambda.PublishLayerVersionInput{
		LayerName:               aws.String(layerName),
		Description:             aws.String(contentHash),
		Content:                 &types.LayerVersionContentInput{ZipFile: zipData},
		CompatibleArchitectures: []types.Architecture{arch},
	})
	if err != nil {
		return "", fmt.Errorf("publishing layer version: %w", err)
	}

	arn := aws.ToString(output.LayerVersionArn)
	log.Successf("Published layer %s version %d", layerName, output.Version)

	if keepVersions > 0 {
		if err := d.pruneLayerVersions(ctx, layerName, keepVersions); err != nil {
			log.Warnf("layer version pruning failed: %v", err)
		}
	}

	return arn, nil
}

func (d *Deployer) pruneLayerVersions(ctx context.Context, layerName string, keep int) error {
	var allVersions []int64
	var nextMarker *string

	for {
		output, err := d.lambda.ListLayerVersions(ctx, &lambda.ListLayerVersionsInput{
			LayerName: aws.String(layerName),
			Marker:    nextMarker,
		})
		if err != nil {
			return fmt.Errorf("listing layer versions: %w", err)
		}

		for _, v := range output.LayerVersions {
			allVersions = append(allVersions, v.Version)
		}

		if output.NextMarker == nil {
			break
		}

		nextMarker = output.NextMarker
	}

	if len(allVersions) <= keep {
		return nil
	}

	sort.Slice(allVersions, func(i, j int) bool {
		return allVersions[i] > allVersions[j]
	})

	toPrune := allVersions[keep:]
	pruned := 0

	for _, v := range toPrune {
		_, err := d.lambda.DeleteLayerVersion(ctx, &lambda.DeleteLayerVersionInput{
			LayerName:     aws.String(layerName),
			VersionNumber: aws.Int64(v),
		})
		if err != nil {
			return fmt.Errorf("deleting layer version %d: %w", v, err)
		}

		pruned++
	}

	if pruned > 0 {
		log.Infof("Pruned %d old layer version(s) for %s (keeping %d)", pruned, layerName, keep)
	}

	return nil
}

func (d *Deployer) getLatestLayerVersion(ctx context.Context, layerName string) (*lambda.GetLayerVersionOutput, error) {
	list, err := d.lambda.ListLayerVersions(ctx, &lambda.ListLayerVersionsInput{
		LayerName: aws.String(layerName),
		MaxItems:  aws.Int32(1),
	})
	if err != nil {
		return nil, fmt.Errorf("listing layer versions: %w", err)
	}

	if len(list.LayerVersions) == 0 {
		return nil, nil
	}

	latest := list.LayerVersions[0]

	output, err := d.lambda.GetLayerVersion(ctx, &lambda.GetLayerVersionInput{
		LayerName:     aws.String(layerName),
		VersionNumber: aws.Int64(latest.Version),
	})
	if err != nil {
		return nil, fmt.Errorf("getting layer version: %w", err)
	}

	return output, nil
}

func packageLayerDir(dir string) (zipData []byte, contentHash string, err error) {
	var buf bytes.Buffer
	hasher := sha256.New()
	w := zip.NewWriter(&buf)

	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if d.IsDir() {
			return nil
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}

		data, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("reading %s: %w", rel, err)
		}

		hasher.Write([]byte(rel))
		hasher.Write(data)

		f, err := w.Create(rel)
		if err != nil {
			return fmt.Errorf("creating zip entry %s: %w", rel, err)
		}

		_, err = f.Write(data)
		return err
	})

	if err != nil {
		return nil, "", err
	}

	if err := w.Close(); err != nil {
		return nil, "", fmt.Errorf("closing zip: %w", err)
	}

	hash := fmt.Sprintf("sha256:%x", hasher.Sum(nil))

	return buf.Bytes(), hash, nil
}
