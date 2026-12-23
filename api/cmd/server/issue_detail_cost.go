//go:build !loadtest

package main

import "net/http"

type issueDetailStart struct{}
type issueDetailCost struct{}

func startIssueDetail() issueDetailStart               { return issueDetailStart{} }
func measureIssueDetail(*http.Request) issueDetailCost { return issueDetailCost{} }
func (*issueDetailCost) mark()                         {}
func (*issueDetailCost) finish()                       {}
