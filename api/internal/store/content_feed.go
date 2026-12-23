package store

import "flow/api/internal/domain"

const contentFeedSetting = "feedItems.v1"

// ContentFeed returns the feed entries of a settings map as their posts,
// meetings and dashboards stand in the same map. An entry only keeps a copy
// from the day it was written: without its source in the map it is left out,
// so a map limited to one reader yields that reader's feed.
func ContentFeed(settings map[string]any) []domain.FeedItem {
	entries := decodeSetting[domain.FeedItem](settings, contentFeedSetting)
	if len(entries) == 0 {
		return entries
	}
	type source struct {
		title, body string
		teamIDs     []string
	}
	sources := map[string]source{}
	for _, item := range decodeSetting[domain.Post](settings, "posts.v1") {
		title := item.Title
		if title == "" {
			title = "New post"
		}
		sources["post:"+item.ID] = source{title, item.Body, item.TeamIDs}
	}
	for _, item := range decodeSetting[domain.Meeting](settings, meetingsSetting) {
		sources["meeting:"+item.ID] = source{item.Title, item.Description, item.TeamIDs}
	}
	for _, item := range decodeSetting[domain.Dashboard](settings, "dashboards.v1") {
		sources["dashboard:"+item.ID] = source{item.Name, "", item.TeamIDs}
	}
	kept := entries[:0]
	for _, entry := range entries {
		current, ok := sources[entry.ResourceType+":"+entry.ResourceID]
		if !ok {
			continue
		}
		entry.Title, entry.Body, entry.TeamIDs = current.title, current.body, current.teamIDs
		if entry.TeamIDs == nil {
			entry.TeamIDs = []string{}
		}
		kept = append(kept, entry)
	}
	return kept
}
