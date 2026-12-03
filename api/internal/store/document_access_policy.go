package store

// TeamDocumentRestrictionsAvailable is enabled with the legacy projection's
// restriction check. Until that projection ships, creating a restriction on
// a filed document would leave a legacy read path able to see it.
const TeamDocumentRestrictionsAvailable = false
