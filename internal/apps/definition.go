// Package apps describes local MCP servers that run as containers. Go decides
// what runs and how: it checks a definition, renders one complete Compose
// project for it and tells the helper on the host which fixed step is next. No
// text from the web reaches a shell or a free Docker option.
package apps

import (
	"errors"
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"familyhub/internal/i18n"
	"familyhub/internal/netguard"
)

// Kinds of local apps.
const (
	KindImage = "image" // an image with a stdio MCP program
	KindNPM   = "npm"
	KindPyPI  = "pypi"
	KindHTTP  = "http" // an image serving MCP over HTTP itself
)

// Definition is what the owner chose. It holds names of secrets, never values.
type Definition struct {
	Slug      string `json:"slug"`
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Reference string `json:"reference"` // image, "name@1.2.3" or "name==1.2.3"
	// Command replaces the entrypoint of an image.
	Command  []string `json:"command,omitempty"`
	Args     []string `json:"args,omitempty"`
	Port     int      `json:"port,omitempty"` // http
	Path     string   `json:"path,omitempty"` // http, default /mcp
	Internet bool     `json:"internet,omitempty"`
	LAN      []string `json:"lan,omitempty"` // host:port in the home network
	Memory   string   `json:"memory"`
	CPUs     string   `json:"cpus"`
	// ImageUser keeps the image's own user, which must not be root.
	ImageUser bool     `json:"image_user,omitempty"`
	Secrets   []string `json:"secrets,omitempty"` // names of environment variables
}

// plain reports text without newlines, control and invisible characters.
func plain(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
	})
}

// Fixed choices of resources.
var (
	Memories = []string{"256M", "512M", "1G"}
	CPUs     = []string{"0.5", "1"}
)

var (
	envName      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,30}$`) // as ./hub allows
	slugPattern  = regexp.MustCompile(`^[a-z][a-z0-9]{0,23}$`)
	imagePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*(:[0-9]{1,5})?(/[a-z0-9][a-z0-9._-]*)*(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?(@sha256:[0-9a-f]{64})?$`)
	imageID      = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	npmPattern   = regexp.MustCompile(`^(@[a-z0-9~-][a-z0-9._~-]*/)?[a-z0-9~-][a-z0-9._~-]*@[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)
	pypiPattern  = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._-]*[A-Za-z0-9])?==[0-9]+(\.[0-9]+)*((a|b|rc)[0-9]+)?(\.post[0-9]+)?$`)
	envPattern   = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	pathPattern  = regexp.MustCompile(`^/[A-Za-z0-9._/-]{0,128}$`)
)

// Variables the Hub sets itself.
var reserved = []string{"HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY", "HOME", "PORT"}

// namesRegistry reports a reference that says where it comes from: a bare name
// could mean an image that exists only on this computer.
func namesRegistry(reference string) bool {
	host, _, found := strings.Cut(reference, "/")
	return found && strings.ContainsAny(host, ".:")
}

// Check refuses anything the helper must not get. Its messages are for the owner.
func (d Definition) Check() error {
	switch {
	case !slugPattern.MatchString(d.Slug):
		return errors.New(i18n.T("Zkratka je z malých písmen a číslic a má nejvýš 24 znaků."))
	case d.Name == "" || utf8.RuneCountInString(d.Name) > 100 || strings.ContainsFunc(d.Name, unicode.IsControl):
		return errors.New(i18n.T("Název je povinný a má nejvýš 100 znaků."))
	case !slices.Contains(Memories, d.Memory) || !slices.Contains(CPUs, d.CPUs):
		return errors.New(i18n.T("Vyberte paměť a procesor z nabídky."))
	case len(d.Reference) > 512:
		return errors.New(i18n.T("Odkaz na aplikaci je příliš dlouhý."))
	}
	image := imagePattern.MatchString(d.Reference) || imageID.MatchString(d.Reference)
	switch d.Kind {
	case KindImage, KindHTTP:
		if !image || !imageID.MatchString(d.Reference) && !namesRegistry(d.Reference) {
			return errors.New(i18n.T("Zadejte obraz i s registrem, například docker.io/library/nginx:1.27 nebo ghcr.io/jmeno/aplikace@sha256:otisk."))
		}
	case KindNPM:
		if !npmPattern.MatchString(d.Reference) {
			return errors.New(i18n.T("Zadejte balíček npm s přesnou verzí, například jméno@1.2.3."))
		}
	case KindPyPI:
		if !pypiPattern.MatchString(d.Reference) {
			return errors.New(i18n.T("Zadejte balíček PyPI s přesnou verzí, například jméno==1.2.3."))
		}
	default:
		return errors.New(i18n.T("Druh aplikace je image, npm, pypi nebo http."))
	}
	if d.Kind == KindHTTP && (d.Port < 1 || d.Port > 65535 || d.Path != "" && !pathPattern.MatchString(d.Path)) {
		return errors.New(i18n.T("Zadejte port a případně cestu aplikace."))
	}
	if len(d.Command) > 0 && d.Kind != KindImage && d.Kind != KindHTTP {
		return errors.New(i18n.T("Vlastní příkaz jde zadat jen u obrazu."))
	}
	if len(d.Command) > 16 || len(d.Args) > 32 {
		return errors.New(i18n.T("Příliš mnoho parametrů."))
	}
	for _, arg := range slices.Concat(d.Command, d.Args) {
		if len(arg) > 4096 || !plain(arg) {
			return errors.New(i18n.T("Parametr je příliš dlouhý nebo obsahuje nepovolené znaky."))
		}
	}
	if len(d.Secrets) > 32 {
		return errors.New(i18n.T("Příliš mnoho tajných údajů."))
	}
	for _, name := range d.Secrets {
		if !envPattern.MatchString(name) || strings.HasPrefix(name, "HUB_") || slices.Contains(reserved, name) {
			return fmt.Errorf(i18n.T("Proměnnou %q nelze použít."), name)
		}
	}
	if len(d.LAN) > 16 {
		return errors.New(i18n.T("Příliš mnoho adres v domácí síti."))
	}
	for _, entry := range d.LAN {
		if _, err := lanEntry(entry); err != nil {
			return err
		}
	}
	return nil
}

// lanEntry normalises one local target. Single names are refused: they could
// name a container of the Hub.
func lanEntry(entry string) (string, error) {
	bad := fmt.Errorf(i18n.T("Adresu %q zadejte jako zařízení:port v domácí síti."), entry)
	i := strings.LastIndexByte(entry, ':')
	if i < 1 {
		return "", bad
	}
	host := netguard.CanonicalHost(strings.Trim(entry[:i], "[]"))
	port, ok := netguard.CanonicalPort(entry[i+1:])
	if !ok {
		return "", bad
	}
	if a, err := netip.ParseAddr(host); err == nil {
		if a.IsLoopback() || a.IsLinkLocalUnicast() || a.IsUnspecified() || a.IsMulticast() {
			return "", bad
		}
	} else if netguard.DockerName(host) {
		return "", fmt.Errorf(i18n.T("Adresa %q patří Dockeru tohoto počítače, ne domácí síti."), entry)
	} else if !strings.Contains(host, ".") || !imagePattern.MatchString(host) {
		return "", bad
	}
	return netguard.JoinHostPort(host, port), nil
}

// Alias is the app's name on its own network.
func (d Definition) Alias() string { return "app-" + d.Slug }

const bridgePort = 8080

// URL is where the gateway reaches the app.
func (d Definition) URL() string {
	port, path := bridgePort, "/mcp"
	if d.Kind == KindHTTP {
		port = d.Port
		if d.Path != "" {
			path = d.Path
		}
	}
	return fmt.Sprintf("http://%s:%d%s", d.Alias(), port, path)
}

// Package splits an npm or PyPI reference into name and version.
func (d Definition) Package() (name, version string) {
	if d.Kind == KindPyPI {
		name, version, _ = strings.Cut(d.Reference, "==")
		return name, version
	}
	i := strings.LastIndexByte(d.Reference, '@')
	if i < 1 {
		return d.Reference, ""
	}
	return d.Reference[:i], d.Reference[i+1:]
}
