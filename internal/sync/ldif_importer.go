package sync

import (
	"fmt"
	"io"
	"regexp"
	"strings"

	gorldif "github.com/go-ldap/ldif"
	"github.com/pfisterer/role-provider-service/internal/common"
)

// ParseLDIF reads an LDIF stream and extracts group→member tuples plus each
// group's "description" attribute.
//
// dnEmailRegexp is applied to each member DN to extract an email address.
// The first capture group is used. Example patterns:
//
//	"mail=([^,]+)"            → extracts "user@dhbw.de" from "mail=user@dhbw.de,ou=..."
//	"uid=([^,@]+@[^,]+)"      → extracts email-shaped uid values
//	"uid=([^,]+)"             → extracts uid (suitable if uids are email addresses)
//
// groupRelationRegexp (optional) maps an LDAP group onto a relation of another
// group: matched against the CN, its named captures "group" and "relation"
// give the target. `^(?P<group>.+)-(?P<relation>dozent|studierende)$` turns
// cn=wwi23seb-dozent into wwi23seb#dozent. A CN that does not match stays a
// plain group with "member" tuples.
func ParseLDIF(r io.Reader, dnEmailRegexp, groupRelationRegexp string) ([]common.TuplePair, map[string]common.GroupMeta, error) {
	re, err := regexp.Compile(dnEmailRegexp)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid dn_email_regexp %q: %w", dnEmailRegexp, err)
	}
	if re.NumSubexp() < 1 {
		return nil, nil, fmt.Errorf("dn_email_regexp %q must contain at least one capture group", dnEmailRegexp)
	}
	relRe, err := compileGroupRelationRegexp(groupRelationRegexp)
	if err != nil {
		return nil, nil, err
	}

	l := &gorldif.LDIF{}
	if err := gorldif.Unmarshal(r, l); err != nil {
		return nil, nil, fmt.Errorf("ldif parse error: %w", err)
	}

	var tuples []common.TuplePair
	// LDIF carries descriptions only; its groups have no kind.
	meta := map[string]common.GroupMeta{}

	for _, entry := range l.Entries {
		e := entry.Entry
		if e == nil {
			continue
		}
		if !isGroupObjectClass(e.GetAttributeValues("objectClass")) {
			continue
		}

		groupID := extractCN(e.DN)
		if groupID == "" {
			continue
		}
		// Strip accidental "group:" prefix.
		groupID = strings.TrimPrefix(groupID, common.GroupPrefix)
		groupID, relation := splitByRelationRegexp(relRe, groupID)
		groupID = common.NormalizeID(groupID)
		// One malformed id refuses the whole file, as for CSV.
		if err := common.ValidateGroupID(groupID); err != nil {
			return nil, nil, fmt.Errorf("ldif entry %q: %w", e.DN, err)
		}

		// A relation group describes the role, not the group it points at, so
		// only a plain group's description lands on the group.
		if desc := strings.TrimSpace(firstValue(e.GetAttributeValues("description"))); desc != "" && relation == common.RelationMember {
			meta[groupID] = common.GroupMeta{Description: desc}
		}

		// Collect member DNs from both "member" and "uniqueMember" attributes.
		memberDNs := append(
			e.GetAttributeValues("member"),
			e.GetAttributeValues("uniqueMember")...,
		)
		for _, dn := range memberDNs {
			email := common.NormalizeID(extractViaRegexp(re, dn))
			if email == "" {
				continue
			}
			if err := common.ValidateEmail(email); err != nil {
				return nil, nil, fmt.Errorf("ldif entry %q, member %q: %w", e.DN, dn, err)
			}
			tuples = append(tuples, common.TuplePair{
				GroupID:    groupID,
				Relation:   relation,
				MemberType: "user",
				MemberID:   email,
			})
		}
	}
	return tuples, meta, nil
}

// CheckRegexps validates the regexps of a source before it is stored, the way ParseLDIF will compile them, so a mistake is a 400 when the source is saved instead of a failed sync later. An LDIF source needs dnEmailRegexp with a capture group; a CSV source uses neither, so they must stay empty there.
func CheckRegexps(sourceType, dnEmailRegexp, groupRelationRegexp string) error {
	if sourceType != common.SourceTypeLDIF {
		if dnEmailRegexp != "" || groupRelationRegexp != "" {
			return fmt.Errorf("dn_email_regexp and group_relation_regexp apply to LDIF sources only")
		}
		return nil
	}
	re, err := regexp.Compile(dnEmailRegexp)
	if err != nil {
		return fmt.Errorf("invalid dn_email_regexp %q: %w", dnEmailRegexp, err)
	}
	if re.NumSubexp() < 1 {
		return fmt.Errorf("dn_email_regexp %q must contain at least one capture group", dnEmailRegexp)
	}
	_, err = compileGroupRelationRegexp(groupRelationRegexp)
	return err
}

// compileGroupRelationRegexp compiles the optional CN→relation mapping and
// checks it names both captures; "" means no mapping.
func compileGroupRelationRegexp(expr string) (*regexp.Regexp, error) {
	if expr == "" {
		return nil, nil
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("invalid group_relation_regexp %q: %w", expr, err)
	}
	if re.SubexpIndex("group") < 0 || re.SubexpIndex("relation") < 0 {
		return nil, fmt.Errorf("group_relation_regexp %q must have named captures (?P<group>…) and (?P<relation>…)", expr)
	}
	return re, nil
}

// splitByRelationRegexp returns the target group and relation for a CN.
func splitByRelationRegexp(re *regexp.Regexp, cn string) (group, relation string) {
	if re == nil {
		return cn, common.RelationMember
	}
	m := re.FindStringSubmatch(cn)
	if m == nil {
		return cn, common.RelationMember
	}
	group = m[re.SubexpIndex("group")]
	relation = m[re.SubexpIndex("relation")]
	if group == "" || relation == "" {
		return cn, common.RelationMember
	}
	return group, relation
}

// firstValue returns the first entry of vals, or "" when there is none.
func firstValue(vals []string) string {
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

// isGroupObjectClass returns true when any objectClass value is a known group type.
func isGroupObjectClass(classes []string) bool {
	for _, cls := range classes {
		switch strings.ToLower(cls) {
		case "groupofnames", "groupofuniquenames", "posixgroup", "group":
			return true
		}
	}
	return false
}

// extractCN returns the first CN value from an LDAP DN string.
func extractCN(dn string) string {
	re := regexp.MustCompile(`(?i)cn=([^,]+)`)
	m := re.FindStringSubmatch(dn)
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

// extractViaRegexp applies re to dn and returns the first capture group.
func extractViaRegexp(re *regexp.Regexp, dn string) string {
	m := re.FindStringSubmatch(dn)
	if len(m) < 2 {
		return ""
	}
	return strings.TrimSpace(m[1])
}
