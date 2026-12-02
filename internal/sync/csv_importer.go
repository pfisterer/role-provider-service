package sync

import (
	"encoding/csv"
	"fmt"
	"io"
	"strings"

	"github.com/pfisterer/role-provider-service/internal/common"
)

// ParseCSV reads a CSV of group memberships and returns TuplePairs plus what the file says about each group (display name, description, kind).
//
// Without a header the columns are group, member and an optional description.
// A header row (first cell "group" or "group_id") is skipped and names the
// columns instead, which is how the optional "relation", "kind" and "display_name" columns are recognised:
//
//	group,member,description,relation,kind,display_name
//	wwi23seb,anna@dhbw.de,Kurs WWI23SEB,dozent,kurs,WWI23SEB
//
// A row without a relation is a plain membership, so files written before
// relations existed import unchanged. Description, kind and display name are per group: the last
// non-empty value for a group wins, except that two different kinds for one group refuse the file.
func ParseCSV(r io.Reader) ([]common.TuplePair, map[string]common.GroupMeta, error) {
	reader := csv.NewReader(r)
	reader.TrimLeadingSpace = true
	reader.Comment = '#'
	reader.FieldsPerRecord = -1 // allow variable columns

	var tuples []common.TuplePair
	meta := map[string]common.GroupMeta{}
	cols := csvColumns{group: 0, member: 1, description: 2, relation: -1, kind: -1, displayName: -1}
	lineNum := 0

	for {
		record, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("csv parse error: %w", err)
		}
		lineNum++

		// Excel's "CSV UTF-8" starts the file with a byte-order mark, which
		// would otherwise stick to the first cell and hide the header.
		if lineNum == 1 && len(record) > 0 {
			record[0] = strings.TrimPrefix(record[0], "\ufeff")
		}

		if lineNum == 1 && isHeader(record) {
			cols, err = headerColumns(record)
			if err != nil {
				return nil, nil, err
			}
			continue
		}

		group := strings.TrimSpace(cell(record, cols.group))
		member := strings.TrimSpace(cell(record, cols.member))
		if group == "" || member == "" {
			continue
		}

		// Strip "group:" prefix if present in the group column.
		group = common.NormalizeID(strings.TrimPrefix(group, common.GroupPrefix))

		// Determine member type.
		memberType, memberID := resolveMember(member)
		t := common.TuplePair{
			GroupID:    group,
			Relation:   common.NormalizeRelation(strings.TrimSpace(cell(record, cols.relation))),
			MemberType: memberType,
			MemberID:   common.NormalizeID(memberID),
		}
		// One malformed id refuses the whole file: importing the rest would leave out members without anyone noticing, and an id with a "," or "#" in it is not a typo to skip but a different group.
		if err := common.ValidateTuple(t); err != nil {
			line, _ := reader.FieldPos(0)
			return nil, nil, fmt.Errorf("csv line %d: %w", line, err)
		}

		m := meta[group]
		if desc := strings.TrimSpace(cell(record, cols.description)); desc != "" {
			m.Description = desc
		}
		if name := strings.TrimSpace(cell(record, cols.displayName)); name != "" {
			m.DisplayName = name
		}
		// Whether the kind is configured is the engine's to check; here only that the file does not contradict itself.
		if kind := common.NormalizeID(cell(record, cols.kind)); kind != "" {
			if m.Kind != "" && m.Kind != kind {
				line, _ := reader.FieldPos(0)
				return nil, nil, fmt.Errorf("csv line %d: group %q has kind %q here and %q before", line, group, kind, m.Kind)
			}
			m.Kind = kind
		}
		meta[group] = m
		tuples = append(tuples, t)
	}
	return tuples, meta, nil
}

// csvColumns holds the index of each known column; -1 means absent.
type csvColumns struct{ group, member, description, relation, kind, displayName int }

func isHeader(record []string) bool {
	if len(record) == 0 {
		return false
	}
	first := strings.TrimSpace(record[0])
	return strings.EqualFold(first, "group") || strings.EqualFold(first, "group_id")
}

// headerColumns maps the header names to indexes. Unknown names are an error:
// a misspelt "relaton" column would otherwise import everyone as a plain member.
func headerColumns(record []string) (csvColumns, error) {
	cols := csvColumns{group: -1, member: -1, description: -1, relation: -1, kind: -1, displayName: -1}
	for i, name := range record {
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "group", "group_id":
			cols.group = i
		case "member", "user", "user_email":
			cols.member = i
		case "description":
			cols.description = i
		case "relation":
			cols.relation = i
		case "kind":
			cols.kind = i
		case "display_name":
			cols.displayName = i
		case "name", "note", "":
			// For the human reading the file; the import ignores it.
		default:
			return cols, fmt.Errorf("csv header: unknown column %q (known: group, member, description, relation, kind, display_name, name/note)", name)
		}
	}
	if cols.group < 0 || cols.member < 0 {
		return cols, fmt.Errorf("csv header must name a group and a member column")
	}
	return cols, nil
}

// cell returns record[i], or "" when the column is absent or the row is short.
func cell(record []string, i int) string {
	if i < 0 || i >= len(record) {
		return ""
	}
	return record[i]
}

// resolveMember returns (type, id) from a member string.
// Accepts "user:email", "group:name", "group:name#relation", "pattern:<email-glob>", or bare email / group name; a group's relation stays in the id (see common.MemberGroup).
func resolveMember(member string) (typ, id string) {
	if strings.HasPrefix(member, common.UserPrefix) {
		return "user", strings.TrimPrefix(member, common.UserPrefix)
	}
	if strings.HasPrefix(member, common.GroupPrefix) {
		return "group", strings.TrimPrefix(member, common.GroupPrefix)
	}
	if strings.HasPrefix(member, common.PatternPrefix) {
		return "pattern", strings.TrimPrefix(member, common.PatternPrefix)
	}
	// Bare value: treat as email (user) if it contains @, otherwise group.
	if strings.Contains(member, "@") {
		return "user", member
	}
	return "group", member
}
