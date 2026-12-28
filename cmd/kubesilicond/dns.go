package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
)

var (
	svcGVR   = schema.GroupVersionResource{Version: "v1", Resource: "services"}
	sliceGVR = schema.GroupVersionResource{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}
)

// syncDNS publishes the VM as <name>.<namespace>.svc: a headless Service with no selector
// plus an EndpointSlice holding the VM IP (none when ip is ""). Both are owned by the
// SiliconVM, so Kubernetes garbage-collects them on delete. An object of that name that is not the
// VM's is left alone. A slice on someone else's Service would send part of its traffic to the VM, so
// none is made, and one that v0.5.1 left there is emptied.
func (d *daemon) syncDNS(ctx context.Context, u *unstructured.Unstructured, ip string, ready bool) error {
	meta := map[string]any{
		"name": u.GetName(), "namespace": u.GetNamespace(),
		"ownerReferences": []any{map[string]any{
			"apiVersion": "kubesilicon.io/v1", "kind": "SiliconVM", "name": u.GetName(), "uid": string(u.GetUID()),
		}},
	}
	endpoints := []any{}
	if ip != "" {
		endpoints = append(endpoints, map[string]any{"addresses": []any{ip}, "conditions": map[string]any{"ready": ready}})
	}
	sliceMeta := map[string]any{"labels": map[string]any{"kubernetes.io/service-name": u.GetName()}}
	for k, v := range meta {
		sliceMeta[k] = v
	}
	var errs []error
	foreign := false
	for _, o := range []struct {
		gvr schema.GroupVersionResource
		obj map[string]any
	}{
		{svcGVR, map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": meta, "spec": map[string]any{"clusterIP": "None"}}},
		{sliceGVR, map[string]any{"apiVersion": "discovery.k8s.io/v1", "kind": "EndpointSlice", "metadata": sliceMeta, "addressType": "IPv4", "endpoints": endpoints}},
	} {
		api := d.c.Resource(o.gvr).Namespace(u.GetNamespace())
		cur, err := api.Get(ctx, u.GetName(), metav1.GetOptions{})
		if err == nil && !slices.ContainsFunc(cur.GetOwnerReferences(), func(r metav1.OwnerReference) bool {
			return r.Kind == "SiliconVM" && r.Name == u.GetName() // any UID: the VM may have been recreated
		}) {
			errs = append(errs, fmt.Errorf("%s %q exists and is not of this VM", o.gvr.Resource, u.GetName()))
			foreign = true
			continue
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return errors.Join(append(errs, err)...) // whose it is decides what comes next
		}
		if foreign { // only the slice gets here
			if err != nil {
				continue
			}
			o.obj["endpoints"] = []any{}
		}
		b, err := json.Marshal(o.obj)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		force := true
		if _, err := api.Patch(ctx, u.GetName(), types.ApplyPatchType, b,
			metav1.PatchOptions{FieldManager: "kubesilicond", Force: &force}); err != nil {
			// Still try the other one: a Service that fails must not leave the slice stale.
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
