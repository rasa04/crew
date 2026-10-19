package main

// How the page shows a name: a picture in place of its drawn face, a display
// name in place of the handle people tag, and an agent's gender and role.
// Kept per device, beside its other settings.
// ponytail: not synced; another device shows the handle and the drawn face
// until set there, until people ride the peer sync.

import (
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

type person struct {
	Avatar  string `json:"avatar,omitempty"`  // a blob file
	Display string `json:"display,omitempty"` // shown instead of the handle; @handle still tags
	Gender  string `json:"gender,omitempty"`  // an agent's: "she" or "he", how its face is drawn and how it speaks of itself in Russian
	Role    string `json:"role,omitempty"`    // an agent's specialization, the kind of agent it runs as (tester, builder…)
}

var (
	picFileRe = regexp.MustCompile(`\.(png|jpe?g|gif|webp)$`)
	roleRe    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
)

func peoplePath(dir string) string { return filepath.Join(dir, "people.json") }

func loadPeople(dir string) map[string]person {
	m := map[string]person{}
	loadJSON(peoplePath(dir), &m)
	return m
}

// setPerson changes what avatar, display, gender and role set; nil leaves it, empty takes it off.
func setPerson(dir, name string, avatar, display, gender, role *string) (map[string]person, error) {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	m := loadPeople(dir)
	if name == "" {
		return m, errors.New("whose: a name")
	}
	p := m[name]
	if avatar != nil {
		if *avatar != "" && (!blobRe.MatchString(*avatar) || !picFileRe.MatchString(*avatar) || !hasBlob(dir, *avatar)) {
			return m, fmt.Errorf("%q is not a picture uploaded here (png, jpeg, gif, webp)", *avatar)
		}
		p.Avatar = *avatar
	}
	if display != nil {
		p.Display = strings.TrimSpace(*display)
		if len([]rune(p.Display)) > 40 {
			return m, errors.New("a display name of 40 characters at most")
		}
		for k, o := range m { // the page shows display names alone: two alike pass for one
			if k != name && p.Display != "" && (strings.EqualFold(o.Display, p.Display) || strings.EqualFold(k, p.Display)) {
				return m, fmt.Errorf("%q is shown for %s already", p.Display, k)
			}
		}
	}
	if gender != nil {
		if *gender != "" && *gender != "she" && *gender != "he" {
			return m, errors.New(`gender: "she" or "he"`)
		}
		p.Gender = *gender
	}
	if role != nil {
		if *role != "" && !roleRe.MatchString(*role) {
			return m, errors.New("role: a word in lower case, like tester")
		}
		p.Role = *role
	}
	if p == (person{}) {
		delete(m, name)
	} else {
		m[name] = p
	}
	return m, saveJSON(peoplePath(dir), m)
}

// christen gives an agent, the first time it joins, the gender fewer agents
// here have, so they come out even, and a name of that gender no one here
// has; it keeps both after.
func christen(dir, name string) (person, error) {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	m := loadPeople(dir)
	p := m[name]
	if p.Gender != "" && p.Display != "" {
		return p, nil
	}
	if p.Gender == "" {
		p.Gender = fewer(m)
	}
	if p.Display == "" {
		p.Display = freeName(m, p.Gender)
	}
	m[name] = p
	return p, saveJSON(peoplePath(dir), m)
}

// newAgent names an agent about to join: a person's name no one here has,
// of the gender fewer agents have, and a handle spelled from it in Latin
// letters (Ева, eva), so the handle says who it is, not what it works on.
func newAgent(dir string) (string, person, error) {
	prefsMu.Lock()
	defer prefsMu.Unlock()
	m := loadPeople(dir)
	p := person{Gender: fewer(m)}
	if p.Display = freeName(m, p.Gender); p.Display == "" {
		return "", p, errors.New("every name is taken")
	}
	h := latin(p.Display)
	for i := 2; ; i++ {
		if _, taken := m[h]; !taken {
			break
		}
		h = fmt.Sprintf("%s-%d", latin(p.Display), i)
	}
	m[h] = p
	return h, p, saveJSON(peoplePath(dir), m)
}

// fewer: the gender fewer agents here have, she on a tie.
func fewer(m map[string]person) string {
	n := 0 // she minus he
	for _, q := range m {
		n += map[string]int{"she": 1, "he": -1}[q.Gender]
	}
	if n > 0 {
		return "he"
	}
	return "she"
}

// freeName: a name of the gender no one here has, at random; empty when none is left.
func freeName(m map[string]person, gender string) string {
	taken := map[string]bool{}
	for _, q := range m {
		taken[q.Display] = true
	}
	free := slices.DeleteFunc(slices.Clone(map[string][]string{"she": sheNames, "he": heNames}[gender]), func(n string) bool { return taken[n] })
	if len(free) == 0 {
		return ""
	}
	return free[rand.IntN(len(free))]
}

var cyrLatin = map[rune]string{'а': "a", 'б': "b", 'в': "v", 'г': "g", 'д': "d", 'е': "e", 'ё': "yo", 'ж': "zh", 'з': "z", 'и': "i", 'й': "y",
	'к': "k", 'л': "l", 'м': "m", 'н': "n", 'о': "o", 'п': "p", 'р': "r", 'с': "s", 'т': "t", 'у': "u", 'ф': "f", 'х': "kh", 'ц': "ts",
	'ч': "ch", 'ш': "sh", 'щ': "shch", 'ъ': "", 'ы': "y", 'ь': "", 'э': "e", 'ю': "yu", 'я': "ya"}

// latin spells a name in Latin letters for a handle: Велислав, velislav.
func latin(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if l, ok := cyrLatin[r]; ok {
			b.WriteString(l)
		} else if r < 128 && (r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// christenAll names the agents that joined before agents had names: those
// with a gender, which only agents get.
func christenAll(dir string) {
	for n, p := range loadPeople(dir) {
		if p.Gender != "" && p.Display == "" {
			if _, err := christen(dir, n); err != nil {
				log.Printf("%s: %v", n, err)
			}
		}
	}
}
