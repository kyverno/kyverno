package report

import (
	"context"
	"errors"
	"testing"

	policyreportv1alpha2 "github.com/kyverno/kyverno/api/policyreport/v1alpha2"
	reportsv1 "github.com/kyverno/kyverno/api/reports/v1"
	versionedfake "github.com/kyverno/kyverno/pkg/client/clientset/versioned/fake"
	"github.com/kyverno/kyverno/pkg/openreports"
	openreportsv1alpha1 "github.com/openreports/reports-api/apis/openreports.io/v1alpha1"
	orfake "github.com/openreports/reports-api/pkg/client/clientset/versioned/fake"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

func TestCreatePermanentReport_ErrorReturnsNilReport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	boom := errors.New("api error")

	t.Run("WgpolicyReportAdapter", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("create", "policyreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, boom
		})
		polr := openreports.NewWGPolAdapter(&policyreportv1alpha2.PolicyReport{
			ObjectMeta: metav1.ObjectMeta{Name: "polr-1", Namespace: "default"},
		})
		res, err := CreatePermanentReport(ctx, polr, client, nil)
		require.ErrorIs(t, err, boom)
		assert.Nil(t, res)
	})

	t.Run("WgpolicyClusterReportAdapter", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("create", "clusterpolicyreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, boom
		})
		cpolr := openreports.NewWGCpolAdapter(&policyreportv1alpha2.ClusterPolicyReport{
			ObjectMeta: metav1.ObjectMeta{Name: "cpolr-1"},
		})
		res, err := CreatePermanentReport(ctx, cpolr, client, nil)
		require.ErrorIs(t, err, boom)
		assert.Nil(t, res)
	})

	t.Run("ReportAdapter", func(t *testing.T) {
		orClient := orfake.NewSimpleClientset()
		orClient.PrependReactor("create", "reports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, boom
		})
		rep := &openreports.ReportAdapter{
			Report: &openreportsv1alpha1.Report{
				ObjectMeta: metav1.ObjectMeta{Name: "rep-1", Namespace: "default"},
			},
		}
		res, err := CreatePermanentReport(ctx, rep, nil, orClient.OpenreportsV1alpha1())
		require.ErrorIs(t, err, boom)
		assert.Nil(t, res)
	})

	t.Run("ClusterReportAdapter", func(t *testing.T) {
		orClient := orfake.NewSimpleClientset()
		orClient.PrependReactor("create", "clusterreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, boom
		})
		crep := &openreports.ClusterReportAdapter{
			ClusterReport: &openreportsv1alpha1.ClusterReport{
				ObjectMeta: metav1.ObjectMeta{Name: "crep-1"},
			},
		}
		res, err := CreatePermanentReport(ctx, crep, nil, orClient.OpenreportsV1alpha1())
		require.ErrorIs(t, err, boom)
		assert.Nil(t, res)
	})
}

func TestUpdateReport_ErrorReturnsNilReport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	boom := errors.New("conflict")

	t.Run("WgpolicyReportAdapter", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("update", "policyreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, boom
		})
		polr := openreports.NewWGPolAdapter(&policyreportv1alpha2.PolicyReport{
			ObjectMeta: metav1.ObjectMeta{Name: "polr-1", Namespace: "default"},
		})
		res, err := UpdateReport(ctx, polr, client, nil)
		require.ErrorIs(t, err, boom)
		assert.Nil(t, res)
	})

	t.Run("WgpolicyClusterReportAdapter", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("update", "clusterpolicyreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, boom
		})
		cpolr := openreports.NewWGCpolAdapter(&policyreportv1alpha2.ClusterPolicyReport{
			ObjectMeta: metav1.ObjectMeta{Name: "cpolr-1"},
		})
		res, err := UpdateReport(ctx, cpolr, client, nil)
		require.ErrorIs(t, err, boom)
		assert.Nil(t, res)
	})

	t.Run("ReportAdapter", func(t *testing.T) {
		orClient := orfake.NewSimpleClientset()
		orClient.PrependReactor("update", "reports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, boom
		})
		rep := &openreports.ReportAdapter{
			Report: &openreportsv1alpha1.Report{
				ObjectMeta: metav1.ObjectMeta{Name: "rep-1", Namespace: "default"},
			},
		}
		res, err := UpdateReport(ctx, rep, nil, orClient.OpenreportsV1alpha1())
		require.ErrorIs(t, err, boom)
		assert.Nil(t, res)
	})

	t.Run("ClusterReportAdapter", func(t *testing.T) {
		orClient := orfake.NewSimpleClientset()
		orClient.PrependReactor("update", "clusterreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, boom
		})
		crep := &openreports.ClusterReportAdapter{
			ClusterReport: &openreportsv1alpha1.ClusterReport{
				ObjectMeta: metav1.ObjectMeta{Name: "crep-1"},
			},
		}
		res, err := UpdateReport(ctx, crep, nil, orClient.OpenreportsV1alpha1())
		require.ErrorIs(t, err, boom)
		assert.Nil(t, res)
	})

	t.Run("EphemeralReport", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("update", "ephemeralreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, boom
		})
		ephr := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{Name: "ephr-1", Namespace: "default"},
		}
		res, err := UpdateReport(ctx, ephr, client, nil)
		require.ErrorIs(t, err, boom)
		assert.Nil(t, res)
	})

	t.Run("ClusterEphemeralReport", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("update", "clusterephemeralreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, boom
		})
		cephr := &reportsv1.ClusterEphemeralReport{
			ObjectMeta: metav1.ObjectMeta{Name: "cephr-1"},
		}
		res, err := UpdateReport(ctx, cephr, client, nil)
		require.ErrorIs(t, err, boom)
		assert.Nil(t, res)
	})
}

func TestCreateEphemeralReport_ErrorReturnsNilReport(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	boom := errors.New("api error")

	t.Run("EphemeralReport", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("create", "ephemeralreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, boom
		})
		ephr := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{Name: "ephr-1", Namespace: "default"},
		}
		res, err := CreateEphemeralReport(ctx, ephr, client)
		require.ErrorIs(t, err, boom)
		assert.Nil(t, res)
	})

	t.Run("ClusterEphemeralReport", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("create", "clusterephemeralreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, boom
		})
		cephr := &reportsv1.ClusterEphemeralReport{
			ObjectMeta: metav1.ObjectMeta{Name: "cephr-1"},
		}
		res, err := CreateEphemeralReport(ctx, cephr, client)
		require.ErrorIs(t, err, boom)
		assert.Nil(t, res)
	})
}

func TestReportCRUD_SuccessAndNilInputs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	client := versionedfake.NewSimpleClientset()
	orClient := orfake.NewSimpleClientset().OpenreportsV1alpha1()

	// Permanent reports: create, update, delete
	polr := openreports.NewWGPolAdapter(&policyreportv1alpha2.PolicyReport{
		ObjectMeta: metav1.ObjectMeta{Name: "polr-ok", Namespace: "default"},
	})
	created, err := CreatePermanentReport(ctx, polr, client, orClient)
	require.NoError(t, err)
	require.NotNil(t, created)
	updated, err := UpdateReport(ctx, created, client, orClient)
	require.NoError(t, err)
	require.NotNil(t, updated)
	require.NoError(t, DeleteReport(ctx, updated, client, orClient))

	cpolr := openreports.NewWGCpolAdapter(&policyreportv1alpha2.ClusterPolicyReport{
		ObjectMeta: metav1.ObjectMeta{Name: "cpolr-ok"},
	})
	created, err = CreatePermanentReport(ctx, cpolr, client, orClient)
	require.NoError(t, err)
	require.NotNil(t, created)
	updated, err = UpdateReport(ctx, created, client, orClient)
	require.NoError(t, err)
	require.NotNil(t, updated)
	require.NoError(t, DeleteReport(ctx, updated, client, orClient))

	rep := &openreports.ReportAdapter{
		Report: &openreportsv1alpha1.Report{
			ObjectMeta: metav1.ObjectMeta{Name: "rep-ok", Namespace: "default"},
		},
	}
	created, err = CreatePermanentReport(ctx, rep, client, orClient)
	require.NoError(t, err)
	require.NotNil(t, created)
	updated, err = UpdateReport(ctx, created, client, orClient)
	require.NoError(t, err)
	require.NotNil(t, updated)
	require.NoError(t, DeleteReport(ctx, updated, client, orClient))

	crep := &openreports.ClusterReportAdapter{
		ClusterReport: &openreportsv1alpha1.ClusterReport{
			ObjectMeta: metav1.ObjectMeta{Name: "crep-ok"},
		},
	}
	created, err = CreatePermanentReport(ctx, crep, client, orClient)
	require.NoError(t, err)
	require.NotNil(t, created)
	updated, err = UpdateReport(ctx, created, client, orClient)
	require.NoError(t, err)
	require.NotNil(t, updated)
	require.NoError(t, DeleteReport(ctx, updated, client, orClient))

	// Ephemeral reports: create, update, delete
	ephr := &reportsv1.EphemeralReport{
		ObjectMeta: metav1.ObjectMeta{Name: "ephr-ok", Namespace: "default"},
	}
	created, err = CreateEphemeralReport(ctx, ephr, client)
	require.NoError(t, err)
	require.NotNil(t, created)
	updated, err = UpdateReport(ctx, created, client, orClient)
	require.NoError(t, err)
	require.NotNil(t, updated)
	require.NoError(t, DeleteReport(ctx, updated, client, orClient))

	cephr := &reportsv1.ClusterEphemeralReport{
		ObjectMeta: metav1.ObjectMeta{Name: "cephr-ok"},
	}
	created, err = CreateEphemeralReport(ctx, cephr, client)
	require.NoError(t, err)
	require.NotNil(t, created)
	updated, err = UpdateReport(ctx, created, client, orClient)
	require.NoError(t, err)
	require.NotNil(t, updated)
	require.NoError(t, DeleteReport(ctx, updated, client, orClient))

	// Typed nil / nil inner reports and untyped nil
	nilReports := []reportsv1.ReportInterface{
		(*openreports.ReportAdapter)(nil),
		&openreports.ReportAdapter{},
		(*openreports.ClusterReportAdapter)(nil),
		&openreports.ClusterReportAdapter{},
		(*openreports.WgpolicyReportAdapter)(nil),
		&openreports.WgpolicyReportAdapter{},
		(*openreports.WgpolicyClusterReportAdapter)(nil),
		&openreports.WgpolicyClusterReportAdapter{},
	}
	for _, r := range nilReports {
		res, err := CreatePermanentReport(ctx, r, client, orClient)
		require.ErrorIs(t, err, errNilReport)
		assert.Nil(t, res)

		res, err = UpdateReport(ctx, r, client, orClient)
		require.ErrorIs(t, err, errNilReport)
		assert.Nil(t, res)

		require.ErrorIs(t, DeleteReport(ctx, r, client, orClient), errNilReport)
		assert.Nil(t, DeepCopy(r))
	}

	nilEphemerals := []reportsv1.ReportInterface{
		(*reportsv1.EphemeralReport)(nil),
		(*reportsv1.ClusterEphemeralReport)(nil),
	}
	for _, r := range nilEphemerals {
		res, err := CreateEphemeralReport(ctx, r, client)
		require.ErrorIs(t, err, errNilReport)
		assert.Nil(t, res)

		res, err = UpdateReport(ctx, r, client, orClient)
		require.ErrorIs(t, err, errNilReport)
		assert.Nil(t, res)

		require.ErrorIs(t, DeleteReport(ctx, r, client, orClient), errNilReport)
		assert.Nil(t, DeepCopy(r))
	}

	// Untyped nil / unknown type
	res, err := CreatePermanentReport(ctx, nil, client, orClient)
	require.Error(t, err)
	assert.Nil(t, res)
	res, err = UpdateReport(ctx, nil, client, orClient)
	require.Error(t, err)
	assert.Nil(t, res)
	res, err = CreateEphemeralReport(ctx, nil, client)
	require.Error(t, err)
	assert.Nil(t, res)
	require.Error(t, DeleteReport(ctx, nil, client, orClient))
	assert.Nil(t, DeepCopy(nil))
}

func TestDeepCopy_Success(t *testing.T) {
	t.Parallel()
	for _, r := range []reportsv1.ReportInterface{
		&openreports.ReportAdapter{Report: &openreportsv1alpha1.Report{ObjectMeta: metav1.ObjectMeta{Name: "r1", Namespace: "default"}}},
		&openreports.ClusterReportAdapter{ClusterReport: &openreportsv1alpha1.ClusterReport{ObjectMeta: metav1.ObjectMeta{Name: "cr1"}}},
		openreports.NewWGPolAdapter(&policyreportv1alpha2.PolicyReport{ObjectMeta: metav1.ObjectMeta{Name: "p1", Namespace: "default"}}),
		openreports.NewWGCpolAdapter(&policyreportv1alpha2.ClusterPolicyReport{ObjectMeta: metav1.ObjectMeta{Name: "cp1"}}),
		&reportsv1.EphemeralReport{ObjectMeta: metav1.ObjectMeta{Name: "e1", Namespace: "default"}},
		&reportsv1.ClusterEphemeralReport{ObjectMeta: metav1.ObjectMeta{Name: "ce1"}},
	} {
		copied := DeepCopy(r)
		require.NotNil(t, copied)
		assert.Equal(t, r.GetName(), copied.GetName())
	}
}

func TestCreatePermanentReport_NilResultReturnsError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("WgpolicyReportAdapter", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("create", "policyreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, (*policyreportv1alpha2.PolicyReport)(nil), nil
		})
		polr := openreports.NewWGPolAdapter(&policyreportv1alpha2.PolicyReport{
			ObjectMeta: metav1.ObjectMeta{Name: "polr-nil", Namespace: "default"},
		})
		res, err := CreatePermanentReport(ctx, polr, client, nil)
		require.ErrorIs(t, err, errNilAPIResult)
		assert.True(t, res == nil, "expected untyped nil ReportInterface, got %T", res)
	})

	t.Run("WgpolicyClusterReportAdapter", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("create", "clusterpolicyreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, (*policyreportv1alpha2.ClusterPolicyReport)(nil), nil
		})
		cpolr := openreports.NewWGCpolAdapter(&policyreportv1alpha2.ClusterPolicyReport{
			ObjectMeta: metav1.ObjectMeta{Name: "cpolr-nil"},
		})
		res, err := CreatePermanentReport(ctx, cpolr, client, nil)
		require.ErrorIs(t, err, errNilAPIResult)
		assert.True(t, res == nil, "expected untyped nil ReportInterface, got %T", res)
	})

	t.Run("ReportAdapter", func(t *testing.T) {
		orClient := orfake.NewSimpleClientset()
		orClient.PrependReactor("create", "reports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, (*openreportsv1alpha1.Report)(nil), nil
		})
		rep := &openreports.ReportAdapter{
			Report: &openreportsv1alpha1.Report{
				ObjectMeta: metav1.ObjectMeta{Name: "rep-nil", Namespace: "default"},
			},
		}
		res, err := CreatePermanentReport(ctx, rep, nil, orClient.OpenreportsV1alpha1())
		require.ErrorIs(t, err, errNilAPIResult)
		assert.True(t, res == nil, "expected untyped nil ReportInterface, got %T", res)
	})

	t.Run("ClusterReportAdapter", func(t *testing.T) {
		orClient := orfake.NewSimpleClientset()
		orClient.PrependReactor("create", "clusterreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, (*openreportsv1alpha1.ClusterReport)(nil), nil
		})
		crep := &openreports.ClusterReportAdapter{
			ClusterReport: &openreportsv1alpha1.ClusterReport{
				ObjectMeta: metav1.ObjectMeta{Name: "crep-nil"},
			},
		}
		res, err := CreatePermanentReport(ctx, crep, nil, orClient.OpenreportsV1alpha1())
		require.ErrorIs(t, err, errNilAPIResult)
		assert.True(t, res == nil, "expected untyped nil ReportInterface, got %T", res)
	})
}

func TestUpdateReport_NilResultReturnsError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("WgpolicyReportAdapter", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("update", "policyreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, (*policyreportv1alpha2.PolicyReport)(nil), nil
		})
		polr := openreports.NewWGPolAdapter(&policyreportv1alpha2.PolicyReport{
			ObjectMeta: metav1.ObjectMeta{Name: "polr-nil", Namespace: "default"},
		})
		res, err := UpdateReport(ctx, polr, client, nil)
		require.ErrorIs(t, err, errNilAPIResult)
		assert.True(t, res == nil, "expected untyped nil ReportInterface, got %T", res)
	})

	t.Run("WgpolicyClusterReportAdapter", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("update", "clusterpolicyreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, (*policyreportv1alpha2.ClusterPolicyReport)(nil), nil
		})
		cpolr := openreports.NewWGCpolAdapter(&policyreportv1alpha2.ClusterPolicyReport{
			ObjectMeta: metav1.ObjectMeta{Name: "cpolr-nil"},
		})
		res, err := UpdateReport(ctx, cpolr, client, nil)
		require.ErrorIs(t, err, errNilAPIResult)
		assert.True(t, res == nil, "expected untyped nil ReportInterface, got %T", res)
	})

	t.Run("ReportAdapter", func(t *testing.T) {
		orClient := orfake.NewSimpleClientset()
		orClient.PrependReactor("update", "reports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, (*openreportsv1alpha1.Report)(nil), nil
		})
		rep := &openreports.ReportAdapter{
			Report: &openreportsv1alpha1.Report{
				ObjectMeta: metav1.ObjectMeta{Name: "rep-nil", Namespace: "default"},
			},
		}
		res, err := UpdateReport(ctx, rep, nil, orClient.OpenreportsV1alpha1())
		require.ErrorIs(t, err, errNilAPIResult)
		assert.True(t, res == nil, "expected untyped nil ReportInterface, got %T", res)
	})

	t.Run("ClusterReportAdapter", func(t *testing.T) {
		orClient := orfake.NewSimpleClientset()
		orClient.PrependReactor("update", "clusterreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, (*openreportsv1alpha1.ClusterReport)(nil), nil
		})
		crep := &openreports.ClusterReportAdapter{
			ClusterReport: &openreportsv1alpha1.ClusterReport{
				ObjectMeta: metav1.ObjectMeta{Name: "crep-nil"},
			},
		}
		res, err := UpdateReport(ctx, crep, nil, orClient.OpenreportsV1alpha1())
		require.ErrorIs(t, err, errNilAPIResult)
		assert.True(t, res == nil, "expected untyped nil ReportInterface, got %T", res)
	})

	t.Run("EphemeralReport", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("update", "ephemeralreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, (*reportsv1.EphemeralReport)(nil), nil
		})
		ephr := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{Name: "ephr-nil", Namespace: "default"},
		}
		res, err := UpdateReport(ctx, ephr, client, nil)
		require.ErrorIs(t, err, errNilAPIResult)
		assert.True(t, res == nil, "expected untyped nil ReportInterface, got %T", res)
	})

	t.Run("ClusterEphemeralReport", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("update", "clusterephemeralreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, (*reportsv1.ClusterEphemeralReport)(nil), nil
		})
		cephr := &reportsv1.ClusterEphemeralReport{
			ObjectMeta: metav1.ObjectMeta{Name: "cephr-nil"},
		}
		res, err := UpdateReport(ctx, cephr, client, nil)
		require.ErrorIs(t, err, errNilAPIResult)
		assert.True(t, res == nil, "expected untyped nil ReportInterface, got %T", res)
	})
}

func TestCreateEphemeralReport_NilResultReturnsError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("EphemeralReport", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("create", "ephemeralreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, (*reportsv1.EphemeralReport)(nil), nil
		})
		ephr := &reportsv1.EphemeralReport{
			ObjectMeta: metav1.ObjectMeta{Name: "ephr-nil", Namespace: "default"},
		}
		res, err := CreateEphemeralReport(ctx, ephr, client)
		require.ErrorIs(t, err, errNilAPIResult)
		assert.True(t, res == nil, "expected untyped nil ReportInterface, got %T", res)
	})

	t.Run("ClusterEphemeralReport", func(t *testing.T) {
		client := versionedfake.NewSimpleClientset()
		client.PrependReactor("create", "clusterephemeralreports", func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, (*reportsv1.ClusterEphemeralReport)(nil), nil
		})
		cephr := &reportsv1.ClusterEphemeralReport{
			ObjectMeta: metav1.ObjectMeta{Name: "cephr-nil"},
		}
		res, err := CreateEphemeralReport(ctx, cephr, client)
		require.ErrorIs(t, err, errNilAPIResult)
		assert.True(t, res == nil, "expected untyped nil ReportInterface, got %T", res)
	})
}
