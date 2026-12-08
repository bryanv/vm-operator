// Copyright (c) 2020 VMware, Inc. All Rights Reserved.
// SPDX-License-Identifier: Apache-2.0

package wcp

// SubjectType defines whether the subject principal privileges is a user or a group.
type SubjectType string

// AccessType controls the kind of privileges a user receives on a supervisor namespace.
type AccessType string

const (
	UserSubjectType SubjectType = "USER"
	EditAccessType  AccessType  = "EDIT"
	ViewAccessType  AccessType  = "VIEW"
)

// Principal represents an entity to be granted privileges (for instance, a user or a group).
type Principal struct {
	Type   SubjectType `json:"subject_type"`
	Name   string      `json:"name"`
	Domain string      `json:"domain"`
}
