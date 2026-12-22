package filemanager

import (
	"path"
	"strings"

	"github.com/ghiac/agentize/model"
)

func OccupiedNames(files []*model.UserFile) map[string]struct{} {
	occupied := make(map[string]struct{}, len(files))
	for _, file := range files {
		if file == nil {
			continue
		}
		if name, err := virtualPath(file.Name); err == nil {
			occupied[name] = struct{}{}
		}
	}
	return occupied
}

func UniquePath(folder, filename string, occupied map[string]struct{}) string {
	base := SafeName(filename)
	candidate := base
	if folder != "" {
		candidate = path.Join(folder, base)
	}
	if _, taken := occupied[candidate]; !taken {
		return candidate
	}
	ext := path.Ext(base)
	stem := strings.TrimSuffix(base, ext)
	if stem == "" {
		stem = "file"
	}
	for n := 2; ; n++ {
		next := stem + " (" + itoa(n) + ")" + ext
		if folder != "" {
			next = path.Join(folder, next)
		}
		if _, taken := occupied[next]; !taken {
			return next
		}
	}
}

func NestedChatLeaf(name string) (folder, leaf string, nested bool) {
	cleaned, err := virtualPath(name)
	if err != nil {
		return "", "", false
	}
	parts := strings.Split(cleaned, "/")
	if len(parts) == 5 && (parts[0] == "chats" || parts[0] == "sessions") && parts[2] == "uploads" && parts[3] != "" && parts[4] != "" {
		return parts[0] + "/" + parts[1], parts[4], true
	}
	if len(parts) == 5 && parts[0] == "chats" && parts[2] == "generated" && parts[3] != "" && parts[4] != "" {
		return parts[0] + "/" + parts[1], parts[4], true
	}
	return "", "", false
}

func FlattenedChatPath(name string, occupied map[string]struct{}) (string, bool) {
	folder, leaf, nested := NestedChatLeaf(name)
	if !nested {
		return name, false
	}
	return UniquePath(folder, leaf, occupied), true
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
