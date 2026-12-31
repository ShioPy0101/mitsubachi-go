package collectionreview

// Folder is a folder the organization already has. Path names it from the top
// of the drive, the folder itself last.
type Folder struct {
	ID   int64    `json:"id"`
	Path []string `json:"path"`
}

// Placement asks for the folder that each file of the recording is saved in,
// in the same request as the station names and the tags. Rails sends it when the
// member chose to have the files placed by their content.
type Placement struct {
	Folders []Folder `json:"folders"`
	// Whole: the recording stays one file, which has one folder.
	Whole bool `json:"whole"`
	// Items are the materials without station names, as with Tagging. Rails sends none.
	Items []TagItem `json:"items"`
}

// SelectedFolder is the folder selected for one material, or for the whole
// recording where ItemID is nil. ID is nil where no folder fits, which is an
// answer: a material that is missing has none.
type SelectedFolder struct {
	ItemID *int64 `json:"item_id"`
	ID     *int64 `json:"folder_id"`
}

// offersFolders reports that the recording has folders to choose from, for
// which it needs the decision model even without station names or tags.
func (m *member) offersFolders() bool {
	return m.input.Placement != nil && len(m.input.Placement.Folders) > 0
}

func (m *member) placement(mentioned map[int64]bool) *Placement {
	if !m.offersFolders() {
		return nil
	}
	placement := *m.input.Placement
	placement.Items = m.unmentioned(mentioned)
	return &placement
}

// selectedFolders are the folders of the plan: those the Gateway selected among
// what it was sent, one for each file. Anything else is left out, and nil means
// that nothing was asked.
func (m *member) selectedFolders() *[]SelectedFolder {
	if !m.offersFolders() || m.progress.Stations == nil || m.progress.Stations.Placements == nil {
		return nil
	}
	sent := make(map[int64]bool, len(m.input.Placement.Folders))
	for _, folder := range m.input.Placement.Folders {
		sent[folder.ID] = true
	}
	// The files still without a folder. The whole recording is under 0, which is no id.
	open := map[int64]bool{}
	if m.input.Placement.Whole {
		open[0] = true
	} else {
		for _, item := range m.input.Items {
			open[item.ID] = true
		}
	}
	selected := []SelectedFolder{}
	for _, folder := range *m.progress.Stations.Placements {
		var file int64
		if folder.ItemID != nil {
			file = *folder.ItemID
		}
		if !open[file] || (folder.ID != nil && !sent[*folder.ID]) {
			m.left.add("folder_not_offered", 1)
			continue
		}
		delete(open, file)
		selected = append(selected, folder)
	}
	return &selected
}
