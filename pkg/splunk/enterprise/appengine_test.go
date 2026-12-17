package enterprise

import (
	"context"
	"testing"

	enterpriseApi "github.com/splunk/splunk-operator/api/enterprise/v4"
	"github.com/splunk/splunk-operator/pkg/splunk/appframework"
	"github.com/splunk/splunk-operator/pkg/splunk/resources"
	spltest "github.com/splunk/splunk-operator/pkg/splunk/test"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var _ appframework.AppEngine = (*appFrameworkEngine)(nil)

func TestAppFrameworkEngineEnsureStatus(t *testing.T) {
	engine := &appFrameworkEngine{}
	target := &enterpriseApi.Standalone{
		TypeMeta: metav1.TypeMeta{Kind: "Standalone"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "standalone",
			Namespace: "test",
		},
	}

	for _, scope := range []enterpriseApi.ScopeType{
		enterpriseApi.ScopeLocal,
		enterpriseApi.ScopeCluster,
	} {
		if err := engine.EnsureStatus(
			context.Background(),
			nil,
			target,
			nil,
			nil,
			scope,
		); err != nil {
			t.Errorf("EnsureStatus(%q) returned error: %v", scope, err)
		}
	}
}

func TestAppFrameworkEngineEnsureRepoState(t *testing.T) {
	engine := &appFrameworkEngine{}
	target := &enterpriseApi.Standalone{
		TypeMeta: metav1.TypeMeta{Kind: "Standalone"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "standalone",
			Namespace: "test",
		},
	}
	appContext := &enterpriseApi.AppDeploymentContext{}
	config := &enterpriseApi.AppFrameworkSpec{}

	if err := engine.EnsureRepoState(
		context.Background(),
		spltest.NewMockClient(),
		target,
		config,
		appContext,
	); err != nil {
		t.Errorf("EnsureRepoState returned error: %v", err)
	}

	if appContext.AppsSrcDeployStatus == nil {
		t.Error("EnsureRepoState did not initialize AppsSrcDeployStatus")
	}
}

func TestAppFrameworkEngineRunClearsStatusWhenSourcesAreRemoved(t *testing.T) {
	engine := &appFrameworkEngine{}
	target := &enterpriseApi.Standalone{
		TypeMeta: metav1.TypeMeta{Kind: "Standalone"},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "standalone",
			Namespace: "test",
		},
	}
	appContext := &enterpriseApi.AppDeploymentContext{
		AppsSrcDeployStatus: map[string]enterpriseApi.AppSrcDeployInfo{
			"old-source": {},
		},
		IsDeploymentInProgress:              true,
		LastAppInfoCheckTime:                123,
		AppsRepoStatusPollInterval:          60,
		AppsStatusMaxConcurrentAppDownloads: 4,
	}
	config := &enterpriseApi.AppFrameworkSpec{} // No sources remain.

	result := engine.Run(
		context.Background(),
		nil,
		target,
		appContext,
		config,
	)

	if result == nil {
		t.Fatal("Run returned a nil reconcile result")
	}
	if result.Requeue {
		t.Error("Run unexpectedly requested an immediate requeue")
	}
	if appContext.AppsSrcDeployStatus != nil {
		t.Error("Run did not clear stale AppsSrcDeployStatus")
	}
	if appContext.IsDeploymentInProgress {
		t.Error("Run did not clear IsDeploymentInProgress")
	}
	if appContext.LastAppInfoCheckTime != 0 {
		t.Errorf("LastAppInfoCheckTime = %d, want 0", appContext.LastAppInfoCheckTime)
	}
	if appContext.AppsRepoStatusPollInterval != 0 {
		t.Errorf("AppsRepoStatusPollInterval = %d, want 0", appContext.AppsRepoStatusPollInterval)
	}
}

func TestAppFrameworkEngineEnsureStagingVolume(t *testing.T) {
	engine := &appFrameworkEngine{}
	podTemplate := &corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "splunk"}},
		},
	}
	config := &enterpriseApi.AppFrameworkSpec{
		AppSources: []enterpriseApi.AppSourceSpec{{Name: "apps"}},
	}

	engine.EnsureStagingVolume(
		context.Background(),
		nil,
		nil,
		podTemplate,
		config,
	)

	foundVolume := false
	for _, volume := range podTemplate.Spec.Volumes {
		if volume.Name == resources.AppVolumeMntName {
			foundVolume = true
			break
		}
	}
	if !foundVolume {
		t.Errorf("pod template is missing the %q staging volume", resources.AppVolumeMntName)
	}

	foundMount := false
	for _, mount := range podTemplate.Spec.Containers[0].VolumeMounts {
		if mount.Name == resources.AppVolumeMntName {
			foundMount = true
			break
		}
	}
	if !foundMount {
		t.Errorf("Splunk container is missing the %q staging mount", resources.AppVolumeMntName)
	}
}

func TestAppFrameworkEngineSetDeployStatus(t *testing.T) {
	engine := &appFrameworkEngine{}
	status := map[string]enterpriseApi.AppSrcDeployInfo{
		"apps": {
			AppDeploymentInfoList: []enterpriseApi.AppDeploymentInfo{
				{RepoState: enterpriseApi.RepoStateActive, DeployStatus: enterpriseApi.DeployStatusComplete},
				{RepoState: enterpriseApi.RepoStateActive, DeployStatus: enterpriseApi.DeployStatusPending},
				{RepoState: enterpriseApi.RepoStateDeleted, DeployStatus: enterpriseApi.DeployStatusComplete},
			},
		},
	}

	engine.SetDeployStatus(
		context.Background(),
		"apps",
		status,
		enterpriseApi.RepoStateActive,
		enterpriseApi.DeployStatusComplete,
		enterpriseApi.DeployStatusInProgress,
	)

	got := status["apps"].AppDeploymentInfoList
	if got[0].DeployStatus != enterpriseApi.DeployStatusInProgress {
		t.Errorf("matching app status = %q, want %q",
			got[0].DeployStatus, enterpriseApi.DeployStatusInProgress)
	}
	if got[1].DeployStatus != enterpriseApi.DeployStatusPending {
		t.Errorf("nonmatching deployment status changed to %q", got[1].DeployStatus)
	}
	if got[2].DeployStatus != enterpriseApi.DeployStatusComplete {
		t.Errorf("nonmatching repo state changed deployment status to %q", got[2].DeployStatus)
	}
}

func TestAppFrameworkEngineUpdatePhaseInfo(t *testing.T) {
	engine := &appFrameworkEngine{}
	status := map[string]enterpriseApi.AppSrcDeployInfo{
		"apps": {
			AppDeploymentInfoList: []enterpriseApi.AppDeploymentInfo{
				{
					RepoState: enterpriseApi.RepoStateActive,
					PhaseInfo: enterpriseApi.PhaseInfo{
						Phase:  enterpriseApi.PhaseInstall,
						Status: enterpriseApi.AppPkgInstallComplete,
					},
					AuxPhaseInfo: []enterpriseApi.PhaseInfo{{}, {}},
				},
				{
					RepoState: enterpriseApi.RepoStateDeleted,
					PhaseInfo: enterpriseApi.PhaseInfo{
						Phase:  enterpriseApi.PhaseInstall,
						Status: enterpriseApi.AppPkgInstallComplete,
					},
				},
			},
		},
	}

	engine.UpdatePhaseInfo(context.Background(), 3, "apps", status)

	got := status["apps"].AppDeploymentInfoList
	if got[0].PhaseInfo.Phase != enterpriseApi.PhaseDownload ||
		got[0].PhaseInfo.Status != enterpriseApi.AppPkgDownloadPending {
		t.Errorf("active app phase = %+v, want download/pending", got[0].PhaseInfo)
	}
	if len(got[0].AuxPhaseInfo) != 3 {
		t.Errorf("active app has %d aux phases, want 3", len(got[0].AuxPhaseInfo))
	}
	if got[1].PhaseInfo.Phase != enterpriseApi.PhaseInstall ||
		got[1].PhaseInfo.Status != enterpriseApi.AppPkgInstallComplete {
		t.Errorf("deleted app phase changed: %+v", got[1].PhaseInfo)
	}
}

func TestAppFrameworkEnginePrunePhaseInfo(t *testing.T) {
	engine := &appFrameworkEngine{}
	status := map[string]enterpriseApi.AppSrcDeployInfo{
		"apps": {
			AppDeploymentInfoList: []enterpriseApi.AppDeploymentInfo{
				{AuxPhaseInfo: []enterpriseApi.PhaseInfo{{}, {}, {}}},
			},
		},
	}

	engine.PrunePhaseInfo(context.Background(), 1, "apps", status)

	got := len(status["apps"].AppDeploymentInfoList[0].AuxPhaseInfo)
	if got != 1 {
		t.Errorf("PrunePhaseInfo left %d aux phases, want 1", got)
	}
}
