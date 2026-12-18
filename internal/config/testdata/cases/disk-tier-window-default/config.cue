// A node with a disk tier and no window written defaults it to 4h (#1523,
// decided 2026-11-02), on a channel, through a template and on the template
// itself; a written window is kept. With no running node the tier is the
// document's node.segdir, the one a node starting on it opens.
node: {
	segdir:      "/var/lib/open-origin/segments"
	segdirQuota: "64GiB"
}

templates: dvr: {}

channels: {
	news: {}
	sports: template: "dvr"
	weather: window: "60s"
}
