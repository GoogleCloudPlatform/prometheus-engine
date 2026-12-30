// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     https://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package operator

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/alertmanager/silence/silencepb"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

const (
	alertmanagerSilenceSyncInterval = 30 * time.Second
	alertmanagerHTTPTimeout         = 10 * time.Second
	alertmanagerSilenceRetention    = 120 * time.Hour // Matches Alertmanager's --data.retention default.
	alertmanagerMaxAPIResponseBytes = 4 * 1024 * 1024
	alertmanagerMaxSnapshotBytes    = 512 * 1024 // Stays safely under etcd's 1 MiB Secret limit.
	alertmanagerSilenceStateExpired = "expired"
)

type apiSilence struct {
	ID          string            `json:"id"`
	Status      apiSilenceStatus  `json:"status"`
	UpdatedAt   time.Time         `json:"updatedAt"`
	StartsAt    time.Time         `json:"startsAt"`
	EndsAt      time.Time         `json:"endsAt"`
	CreatedBy   string            `json:"createdBy"`
	Comment     string            `json:"comment"`
	Matchers    []apiMatcher      `json:"matchers"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

type apiSilenceStatus struct {
	State string `json:"state"`
}

type apiMatcher struct {
	Name    string `json:"name"`
	Value   string `json:"value"`
	IsRegex *bool  `json:"isRegex"`
	IsEqual *bool  `json:"isEqual"`
}

// alertmanagerSilenceSyncer periodically snapshots active and pending silences
// from Alertmanager's HTTP v2 API into Secret/alertmanager so config-init can
// restore /alertmanager-data/silences across pod restarts.
type alertmanagerSilenceSyncer struct {
	logger     logr.Logger
	namespace  string
	kubeClient client.Client
	httpClient *http.Client
}

func setupAlertmanagerSilenceSyncer(op *Operator) error {
	syncer := &alertmanagerSilenceSyncer{
		logger:     op.logger.WithName("alertmanager-silence-syncer"),
		namespace:  op.opts.OperatorNamespace,
		kubeClient: op.manager.GetClient(),
		httpClient: op.opts.CollectorHTTPClient,
	}
	return op.manager.Add(manager.RunnableFunc(func(ctx context.Context) error {
		if !op.manager.GetCache().WaitForCacheSync(ctx) {
			return nil
		}
		ticker := time.NewTicker(alertmanagerSilenceSyncInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-ticker.C:
				if err := syncer.syncOnce(ctx); err != nil {
					syncer.logger.Error(err, "failed to sync managed alertmanager silences")
				}
			}
		}
	}))
}

func (s *alertmanagerSilenceSyncer) syncOnce(ctx context.Context) error {
	endpoint, ok, err := s.alertmanagerEndpoint(ctx)
	if err != nil || !ok {
		return err
	}
	silences, err := s.fetchSilences(ctx, endpoint)
	if err != nil {
		return fmt.Errorf("fetch silences from %s: %w", endpoint, err)
	}
	snapshot, err := encodeSilencesSnapshot(silences, time.Now().UTC())
	if err != nil {
		return fmt.Errorf("encode silences snapshot: %w", err)
	}
	return s.persistSnapshot(ctx, snapshot)
}

func (s *alertmanagerSilenceSyncer) alertmanagerEndpoint(ctx context.Context) (string, bool, error) {
	key := client.ObjectKey{Namespace: s.namespace, Name: NameAlertmanager}

	var sset appsv1.StatefulSet
	if err := s.kubeClient.Get(ctx, key, &sset); err != nil {
		return "", false, client.IgnoreNotFound(err)
	}
	if sset.Status.ReadyReplicas == 0 {
		return "", false, nil
	}

	var svc corev1.Service
	if err := s.kubeClient.Get(ctx, key, &svc); err != nil {
		return "", false, client.IgnoreNotFound(err)
	}
	if len(svc.Spec.Ports) == 0 {
		return "", false, nil
	}
	return net.JoinHostPort(fmt.Sprintf("%s.%s", svc.Name, svc.Namespace), strconv.Itoa(int(svc.Spec.Ports[0].Port))), true, nil
}

func (s *alertmanagerSilenceSyncer) fetchSilences(ctx context.Context, endpoint string) ([]apiSilence, error) {
	reqCtx, cancel := context.WithTimeout(ctx, alertmanagerHTTPTimeout)
	defer cancel()

	silencesURL := (&url.URL{Scheme: "http", Host: endpoint, Path: "/api/v2/silences"}).String()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, silencesURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, alertmanagerMaxAPIResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > alertmanagerMaxAPIResponseBytes {
		return nil, fmt.Errorf("response body exceeded %d bytes", alertmanagerMaxAPIResponseBytes)
	}
	var silences []apiSilence
	if err := json.Unmarshal(body, &silences); err != nil {
		return nil, err
	}
	return silences, nil
}

// encodeSilencesSnapshot encodes active and pending silences in Alertmanager's
// varint-length-delimited silencepb.MeshSilence snapshot wire format.
func encodeSilencesSnapshot(silences []apiSilence, now time.Time) ([]byte, error) {
	live := make([]*apiSilence, 0, len(silences))
	for i := range silences {
		sil := &silences[i]
		if sil.ID == "" || sil.Status.State == alertmanagerSilenceStateExpired || !sil.EndsAt.After(now) {
			continue
		}
		live = append(live, sil)
	}
	if len(live) == 0 {
		return nil, nil
	}
	slices.SortFunc(live, func(a, b *apiSilence) int { return cmp.Compare(a.ID, b.ID) })

	marshalOpts := proto.MarshalOptions{Deterministic: true}
	var out, msgBuf []byte
	for _, sil := range live {
		var err error
		msgBuf, err = marshalOpts.MarshalAppend(msgBuf[:0], toMeshSilence(sil))
		if err != nil {
			return nil, fmt.Errorf("marshal silence %q: %w", sil.ID, err)
		}
		out = protowire.AppendVarint(out, uint64(len(msgBuf)))
		out = append(out, msgBuf...)
		if len(out) > alertmanagerMaxSnapshotBytes {
			return nil, fmt.Errorf("silences snapshot exceeded %d byte limit (%d silences)", alertmanagerMaxSnapshotBytes, len(live))
		}
	}
	return out, nil
}

func toMeshSilence(sil *apiSilence) *silencepb.MeshSilence {
	matchers := make([]*silencepb.Matcher, len(sil.Matchers))
	for i, m := range sil.Matchers {
		matchers[i] = &silencepb.Matcher{
			Type:    matcherType(ptr.Deref(m.IsEqual, true), ptr.Deref(m.IsRegex, false)),
			Name:    m.Name,
			Pattern: m.Value,
		}
	}
	updatedAt := sil.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = sil.StartsAt
	}
	endsAtUTC := sil.EndsAt.UTC()
	return &silencepb.MeshSilence{
		Silence: &silencepb.Silence{
			Id: sil.ID,
			// Populate both Matchers (<= v0.28) and MatcherSets (>= v0.33).
			Matchers:    matchers,
			MatcherSets: []*silencepb.MatcherSet{{Matchers: matchers}},
			StartsAt:    timestamppb.New(sil.StartsAt.UTC()),
			EndsAt:      timestamppb.New(endsAtUTC),
			UpdatedAt:   timestamppb.New(updatedAt.UTC()),
			CreatedBy:   sil.CreatedBy,
			Comment:     sil.Comment,
			Annotations: sil.Annotations,
		},
		ExpiresAt: timestamppb.New(endsAtUTC.Add(alertmanagerSilenceRetention)),
	}
}

func matcherType(isEqual, isRegex bool) silencepb.Matcher_Type {
	switch {
	case !isEqual && !isRegex:
		return silencepb.Matcher_NOT_EQUAL
	case isEqual && isRegex:
		return silencepb.Matcher_REGEXP
	case !isEqual && isRegex:
		return silencepb.Matcher_NOT_REGEXP
	default:
		return silencepb.Matcher_EQUAL
	}
}

func (s *alertmanagerSilenceSyncer) persistSnapshot(ctx context.Context, snapshot []byte) error {
	var existing corev1.Secret
	key := client.ObjectKey{Namespace: s.namespace, Name: AlertmanagerSecretName}
	if err := s.kubeClient.Get(ctx, key, &existing); err != nil {
		return client.IgnoreNotFound(err)
	}
	current, exists := existing.Data[AlertmanagerSilencesKey]
	if (len(snapshot) == 0 && !exists) || (len(snapshot) > 0 && bytes.Equal(current, snapshot)) {
		return nil
	}

	patch := existing.DeepCopy()
	if patch.Data == nil {
		patch.Data = make(map[string][]byte)
	}
	if len(snapshot) == 0 {
		delete(patch.Data, AlertmanagerSilencesKey)
	} else {
		patch.Data[AlertmanagerSilencesKey] = snapshot
	}
	return s.kubeClient.Patch(ctx, patch, client.MergeFrom(&existing))
}
