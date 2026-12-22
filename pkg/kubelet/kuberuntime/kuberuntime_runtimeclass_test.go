/*
Copyright The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package kuberuntime

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	utilfeature "k8s.io/apiserver/pkg/util/feature"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/util/flowcontrol"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	"k8s.io/ktesting"
	"k8s.io/kubernetes/pkg/features"
	kubecontainer "k8s.io/kubernetes/pkg/kubelet/container"
	containertest "k8s.io/kubernetes/pkg/kubelet/container/testing"
	"k8s.io/kubernetes/pkg/kubelet/runtimeclass"
	rctest "k8s.io/kubernetes/pkg/kubelet/runtimeclass/testing"
)

// TestSyncPodRestartAfterRuntimeClassChange checks that a container restarts in
// its running sandbox after the pod's RuntimeClass was deleted or recreated.
func TestSyncPodRestartAfterRuntimeClassChange(t *testing.T) {
	const className = "test-class"
	// "other" is a valid handler, but unlike "original" it does not support user namespaces.
	handlers := map[string]kubecontainer.RuntimeHandler{
		"original": {Name: "original", SupportsUserNamespaces: true},
		"other":    {Name: "other"},
	}

	for _, change := range []struct {
		name       string
		newHandler string
	}{
		{name: "RuntimeClass deleted"},
		{name: "RuntimeClass recreated with another handler", newHandler: "other"},
	} {
		for _, test := range []struct {
			name           string
			hostUsers      *bool
			imageCRIGateOn bool
		}{
			{name: "hostUsers unset"},
			{name: "hostUsers false", hostUsers: new(false)},
			{name: "RuntimeClassInImageCriAPI enabled", imageCRIGateOn: true},
		} {
			t.Run(change.name+"/"+test.name, func(t *testing.T) {
				featuregatetesting.SetFeatureGateDuringTest(t, utilfeature.DefaultFeatureGate, features.RuntimeClassInImageCriAPI, test.imageCRIGateOn)
				tCtx := ktesting.Init(t)
				client := fake.NewClientset(rctest.NewRuntimeClass(className, "original"))
				rcm := runtimeclass.NewManager(client)
				defer rctest.StartManagerSync(tCtx, rcm)()

				fakeRuntime, _, m, err := createTestRuntimeManager(tCtx)
				require.NoError(t, err)
				m.runtimeClassManager = rcm
				m.runtimeHelper = &containertest.FakeRuntimeHelper{RuntimeHandlers: handlers}

				name := className
				pod := &v1.Pod{
					ObjectMeta: metav1.ObjectMeta{UID: "12345678", Name: "foo", Namespace: "new"},
					Spec: v1.PodSpec{
						RuntimeClassName: &name,
						HostUsers:        test.hostUsers,
						RestartPolicy:    v1.RestartPolicyAlways,
						SecurityContext:  &v1.PodSecurityContext{},
						Containers:       []v1.Container{{Name: "app", Image: "busybox", ImagePullPolicy: v1.PullIfNotPresent}},
					},
				}
				backOff := flowcontrol.NewBackOff(time.Second, time.Minute)
				result := m.SyncPod(tCtx, pod, &kubecontainer.PodStatus{}, nil, backOff, false)
				require.NoError(t, result.Error())
				require.Len(t, fakeRuntime.Containers, 1)
				for id := range fakeRuntime.Containers {
					require.NoError(t, fakeRuntime.StopContainer(tCtx, id, 0))
				}

				rcClient := client.NodeV1().RuntimeClasses()
				require.NoError(t, rcClient.Delete(tCtx, className, metav1.DeleteOptions{}))
				if change.newHandler != "" {
					_, err := rcClient.Create(tCtx, rctest.NewRuntimeClass(className, change.newHandler), metav1.CreateOptions{})
					require.NoError(t, err)
				}
				require.Eventually(t, func() bool {
					handler, err := rcm.LookupRuntimeHandler(&name)
					return handler == change.newHandler && (err != nil) == (change.newHandler == "")
				}, 10*time.Second, 10*time.Millisecond, "RuntimeClass change not seen")

				runtimePod, err := m.GetPod(tCtx, pod.UID)
				require.NoError(t, err)
				podStatus, err := m.GetPodStatus(tCtx, runtimePod)
				require.NoError(t, err)
				result = m.SyncPod(tCtx, pod, podStatus, nil, backOff, false)
				require.NoError(t, result.Error())
				require.Len(t, fakeRuntime.Containers, 2, "container was not restarted")
				require.Len(t, fakeRuntime.Sandboxes, 1, "sandbox must be kept")
			})
		}
	}
}

// TestSyncPodNewSandboxAfterRuntimeClassChange checks that a new sandbox uses
// the current RuntimeClass, not the handler of the sandbox it replaces.
func TestSyncPodNewSandboxAfterRuntimeClassChange(t *testing.T) {
	const className = "test-class"
	for _, test := range []struct {
		name       string
		newHandler string
	}{
		{name: "RuntimeClass deleted"},
		{name: "RuntimeClass recreated with another handler", newHandler: "other"},
	} {
		t.Run(test.name, func(t *testing.T) {
			tCtx := ktesting.Init(t)
			client := fake.NewClientset(rctest.NewRuntimeClass(className, "original"))
			rcm := runtimeclass.NewManager(client)
			defer rctest.StartManagerSync(tCtx, rcm)()

			fakeRuntime, _, m, err := createTestRuntimeManager(tCtx)
			require.NoError(t, err)
			m.runtimeClassManager = rcm

			name := className
			pod := &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{UID: "12345678", Name: "foo", Namespace: "new"},
				Spec: v1.PodSpec{
					RuntimeClassName: &name,
					RestartPolicy:    v1.RestartPolicyAlways,
					SecurityContext:  &v1.PodSecurityContext{},
					Containers:       []v1.Container{{Name: "app", Image: "busybox", ImagePullPolicy: v1.PullIfNotPresent}},
				},
			}
			backOff := flowcontrol.NewBackOff(time.Second, time.Minute)
			result := m.SyncPod(tCtx, pod, &kubecontainer.PodStatus{}, nil, backOff, false)
			require.NoError(t, result.Error())
			for id := range fakeRuntime.Sandboxes {
				require.NoError(t, fakeRuntime.StopPodSandbox(tCtx, id))
			}

			rcClient := client.NodeV1().RuntimeClasses()
			require.NoError(t, rcClient.Delete(tCtx, className, metav1.DeleteOptions{}))
			if test.newHandler != "" {
				_, err := rcClient.Create(tCtx, rctest.NewRuntimeClass(className, test.newHandler), metav1.CreateOptions{})
				require.NoError(t, err)
			}
			require.Eventually(t, func() bool {
				handler, err := rcm.LookupRuntimeHandler(&name)
				return handler == test.newHandler && (err != nil) == (test.newHandler == "")
			}, 10*time.Second, 10*time.Millisecond, "RuntimeClass change not seen")

			runtimePod, err := m.GetPod(tCtx, pod.UID)
			require.NoError(t, err)
			podStatus, err := m.GetPodStatus(tCtx, runtimePod)
			require.NoError(t, err)
			result = m.SyncPod(tCtx, pod, podStatus, nil, backOff, false)
			if test.newHandler == "" {
				require.ErrorContains(t, result.Error(), "not found")
				require.Len(t, fakeRuntime.Sandboxes, 1)
				return
			}
			require.NoError(t, result.Error())
			require.Len(t, fakeRuntime.Sandboxes, 2)
			var handlers []string
			for _, sandbox := range fakeRuntime.Sandboxes {
				handlers = append(handlers, sandbox.RuntimeHandler)
			}
			require.ElementsMatch(t, []string{"original", test.newHandler}, handlers)
		})
	}
}
