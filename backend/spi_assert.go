package main

import gp "github.com/Paca-AI/plugin-sdk-go/gitprovider"

// Compile-time proof that the provider implements the SPI and exactly the
// optional interfaces Describe declares.
var (
	_ gp.Provider          = (*provider)(nil)
	_ gp.ReviewLister      = (*provider)(nil)
	_ gp.ThreadResolver    = (*provider)(nil)
	_ gp.FileReader        = (*provider)(nil)
	_ gp.CodeSearcher      = (*provider)(nil)
	_ gp.LabelManager      = (*provider)(nil)
	_ gp.ReviewerRequester = (*provider)(nil)
	_ gp.Merger            = (*provider)(nil)
	_ gp.CheckRerunner     = (*provider)(nil)
	_ gp.WebhookManager    = (*provider)(nil)
	_ gp.IdentityDeleter   = (*provider)(nil)
	_ gp.IdentityDescriber = (*provider)(nil)
	_ gp.BranchManager     = (*provider)(nil)
)
