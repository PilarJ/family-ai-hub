package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"familyhub/internal/config"
	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/identity"
	"familyhub/internal/oauth"
	"familyhub/internal/ui"

	"github.com/jackc/pgx/v5/pgxpool"
)

// adminCommands is keyed by the subcommand words, for example "principal list".
var adminCommands = map[string]func(ctx context.Context, args []string) error{}

func init() {
	commands["admin"] = command{i18n.T("správa účtů, prostorů a připojení na hostiteli"), runAdmin}
	for name, run := range map[string]func(context.Context, []string) error{
		"principal create":    adminPrincipalCreate,
		"principal list":      adminPrincipalList,
		"principal disable":   adminPrincipalStatus("disabled"),
		"principal enable":    adminPrincipalStatus("active"),
		"principal tools":     adminPrincipalTools,
		"grant":               adminGrant,
		"revoke-grant":        adminRevokeGrant,
		"invite":              adminInvite,
		"token create":        adminTokenCreate,
		"connection list":     adminConnectionList,
		"connection revoke":   adminConnectionRevoke,
		"consent":             adminConsent,
		"oauth-client create": adminOAuthClientCreate,
		"demo-seed":           adminDemoSeed,
	} {
		adminCommands[name] = run
	}
}

func runAdmin(ctx context.Context, args []string) error {
	for _, words := range []int{2, 1} {
		if len(args) >= words {
			if run := adminCommands[strings.Join(args[:words], " ")]; run != nil {
				err := run(ctx, args[words:])
				if errors.Is(err, flag.ErrHelp) {
					return nil
				}
				return err
			}
		}
	}
	names := make([]string, 0, len(adminCommands))
	for n := range adminCommands {
		names = append(names, n)
	}
	slices.Sort(names)
	return fmt.Errorf(i18n.T("použití: hubd admin <%s> [volby]"), strings.Join(names, " | "))
}

// stringList collects a repeatable or comma separated flag.
type stringList []string

func (l *stringList) String() string { return strings.Join(*l, ",") }

func (l *stringList) Set(v string) error {
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			*l = append(*l, p)
		}
	}
	return nil
}

type adminFlags struct {
	*flag.FlagSet
	json *bool
}

func newAdminFlags(name string) adminFlags {
	fs := flag.NewFlagSet("admin "+name, flag.ContinueOnError)
	return adminFlags{fs, fs.Bool("json", false, i18n.T("strojově čitelný výstup"))}
}

// parse rejects leftover arguments and missing required flags.
func (f adminFlags) parse(args []string, required ...string) error {
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() > 0 {
		return fmt.Errorf(i18n.T("nečekaný argument %q"), f.Arg(0))
	}
	for _, name := range required {
		if f.Lookup(name).Value.String() == "" {
			return fmt.Errorf(i18n.T("chybí povinná volba --%s"), name)
		}
	}
	return nil
}

// withAccounts runs fn as the host administrator (nil actor).
func withAccounts(ctx context.Context, fn func(*identity.Service, *pgxpool.Pool) error) error {
	pool, err := openPool(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	return fn(identity.New(pool), pool)
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// done reports a change that has no data of its own.
func (f adminFlags) done(message string) error {
	if *f.json {
		return printJSON(map[string]bool{"ok": true})
	}
	fmt.Println(message)
	return nil
}

func table(header string, rows []string) error {
	w := tabwriter.NewWriter(os.Stdout, 2, 0, 2, ' ', 0)
	fmt.Fprintln(w, header)
	for _, r := range rows {
		fmt.Fprintln(w, r)
	}
	return w.Flush()
}

func adminPrincipalCreate(ctx context.Context, args []string) error {
	f := newAdminFlags("principal create")
	var in domain.NewPrincipal
	var guardians stringList
	f.StringVar(&in.Name, "name", "", i18n.T("přihlašovací jméno"))
	f.StringVar(&in.DisplayName, "display", "", i18n.T("zobrazované jméno"))
	profile := f.String("profile", "adult", i18n.T("adult, child, voice nebo service"))
	f.BoolVar(&in.IsOwner, "owner", false, i18n.T("vlastník instalace"))
	role := f.String("home-role", "", i18n.T("home_reader nebo home_admin"))
	f.Var(&guardians, "guardian", i18n.T("rodič dětského profilu (lze opakovat)"))
	f.BoolVar(&in.ChildCanWrite, "child-write", false, i18n.T("dítě smí zapisovat do svého prostoru"))
	if err := f.parse(args, "name"); err != nil {
		return err
	}
	in.Profile, in.HomeRole, in.Guardians = domain.Profile(*profile), domain.Role(*role), guardians
	return withAccounts(ctx, func(s *identity.Service, _ *pgxpool.Pool) error {
		p, err := s.CreatePrincipal(ctx, nil, in)
		if err != nil {
			return err
		}
		if *f.json {
			return printJSON(p)
		}
		fmt.Printf(i18n.T("Účet %s vytvořen.\n"), p.Name)
		return nil
	})
}

func adminPrincipalList(ctx context.Context, args []string) error {
	f := newAdminFlags("principal list")
	if err := f.parse(args); err != nil {
		return err
	}
	return withAccounts(ctx, func(s *identity.Service, _ *pgxpool.Pool) error {
		list, err := s.ListPrincipals(ctx, nil)
		if err != nil {
			return err
		}
		if *f.json {
			return printJSON(list)
		}
		var rows []string
		for _, p := range list {
			rows = append(rows, fmt.Sprintf("%s\t%s\t%s\t%t\t%s", p.Name, p.DisplayName, p.Profile, p.IsOwner, p.Status))
		}
		return table(i18n.T("JMÉNO\tZOBRAZENÍ\tPROFIL\tVLASTNÍK\tSTAV"), rows)
	})
}

func adminPrincipalStatus(status string) func(context.Context, []string) error {
	return func(ctx context.Context, args []string) error {
		f := newAdminFlags("principal " + status)
		name := f.String("name", "", i18n.T("přihlašovací jméno"))
		if err := f.parse(args, "name"); err != nil {
			return err
		}
		return withAccounts(ctx, func(s *identity.Service, _ *pgxpool.Pool) error {
			if err := s.SetPrincipalStatus(ctx, nil, *name, status); err != nil {
				return err
			}
			return f.done(i18n.T("Stav účtu změněn."))
		})
	}
}

func adminPrincipalTools(ctx context.Context, args []string) error {
	f := newAdminFlags("principal tools")
	name := f.String("name", "", i18n.T("přihlašovací jméno"))
	var tools stringList
	f.Var(&tools, "tools", i18n.T("povolené nástroje oddělené čárkou"))
	reset := f.Bool("reset", false, i18n.T("vrátit výchozí nástroje profilu"))
	none := f.Bool("none", false, i18n.T("nepovolit žádný nástroj"))
	if err := f.parse(args, "name"); err != nil {
		return err
	}
	chosen := 0
	for _, set := range []bool{len(tools) > 0, *reset, *none} {
		if set {
			chosen++
		}
	}
	if chosen != 1 {
		return errors.New(i18n.T("zadejte právě jednu z voleb --tools, --reset nebo --none"))
	}
	list := []string(tools)
	if *none {
		list = []string{}
	}
	return withAccounts(ctx, func(s *identity.Service, _ *pgxpool.Pool) error {
		if err := s.SetAllowedTools(ctx, nil, *name, list); err != nil {
			return err
		}
		return f.done(i18n.T("Nástroje účtu upraveny."))
	})
}

func adminGrant(ctx context.Context, args []string) error {
	f := newAdminFlags("grant")
	principal := f.String("principal", "", i18n.T("účet"))
	space := f.String("space", "", i18n.T("prostor, například home nebo child:anna"))
	role := f.String("role", "", i18n.T("role v prostoru"))
	if err := f.parse(args, "principal", "space", "role"); err != nil {
		return err
	}
	return withAccounts(ctx, func(s *identity.Service, _ *pgxpool.Pool) error {
		if err := s.Grant(ctx, nil, *principal, *space, domain.Role(*role)); err != nil {
			return err
		}
		return f.done(i18n.T("Role přidělena."))
	})
}

func adminRevokeGrant(ctx context.Context, args []string) error {
	f := newAdminFlags("revoke-grant")
	principal := f.String("principal", "", i18n.T("účet"))
	space := f.String("space", "", i18n.T("prostor"))
	if err := f.parse(args, "principal", "space"); err != nil {
		return err
	}
	return withAccounts(ctx, func(s *identity.Service, _ *pgxpool.Pool) error {
		if err := s.RevokeGrant(ctx, nil, *principal, *space); err != nil {
			return err
		}
		return f.done(i18n.T("Role odebrána."))
	})
}

func adminInvite(ctx context.Context, args []string) error {
	var l config.Loader
	defaultBase := l.String("HUB_BASE_URL", "")
	issuer := l.String("HUB_OIDC_ISSUER", "")
	timezone := l.String("HUB_TIMEZONE", "Europe/Prague")
	if err := l.Err(); err != nil {
		return err
	}
	f := newAdminFlags("invite")
	principal := f.String("principal", "", i18n.T("účet"))
	base := f.String("base-url", defaultBase, i18n.T("adresa Hubu pro odkaz"))
	ttl := f.Duration("ttl", identity.DefaultInviteTTL, i18n.T("platnost pozvánky"))
	if err := f.parse(args, "principal", "base-url"); err != nil {
		return err
	}
	if err := ui.SetTimezone(timezone); err != nil {
		return err
	}
	return withAccounts(ctx, func(s *identity.Service, _ *pgxpool.Pool) error {
		token, expires, err := s.CreateInvite(ctx, nil, *principal, *ttl)
		if err != nil {
			return err
		}
		root := strings.TrimRight(*base, "/")
		out := map[string]any{"principal": *principal, "url": root + "/invite/" + token, "expires_at": expires.UTC()}
		if issuer != "" {
			out["oidc_url"] = root + "/oauth/oidc/invite/" + token
		}
		if *f.json {
			return printJSON(out)
		}
		fmt.Printf(i18n.T("Jednorázová pozvánka pro %s (platí do %s):\n%s\n"), *principal,
			ui.Funcs["local"].(func(any) string)(expires.Truncate(time.Minute)), out["url"])
		if issuer != "" {
			fmt.Printf(i18n.T("Přijetí přes externí účet:\n%s\n"), out["oidc_url"])
		}
		return nil
	})
}

func adminTokenCreate(ctx context.Context, args []string) error {
	f := newAdminFlags("token create")
	principal := f.String("principal", "", i18n.T("účet"))
	name := f.String("name", "", i18n.T("název tokenu"))
	if err := f.parse(args, "principal", "name"); err != nil {
		return err
	}
	return withAccounts(ctx, func(s *identity.Service, _ *pgxpool.Pool) error {
		token, c, err := s.CreatePAT(ctx, nil, *principal, *name)
		if err != nil {
			return err
		}
		if *f.json {
			return printJSON(map[string]string{"principal": *principal, "connection_id": c.ID, "token": token})
		}
		fmt.Printf(i18n.T("Osobní token (zobrazí se jen teď, platí jen v místní síti):\n%s\n"), token)
		return nil
	})
}

func adminConnectionList(ctx context.Context, args []string) error {
	f := newAdminFlags("connection list")
	principal := f.String("principal", "", i18n.T("jen tento účet"))
	if err := f.parse(args); err != nil {
		return err
	}
	return withAccounts(ctx, func(s *identity.Service, _ *pgxpool.Pool) error {
		list, err := s.ListConnections(ctx, nil, *principal)
		if err != nil {
			return err
		}
		if *f.json {
			return printJSON(list)
		}
		people, err := s.ListPrincipals(ctx, nil)
		if err != nil {
			return err
		}
		names := map[string]string{}
		for _, p := range people {
			names[p.ID] = p.Name
		}
		var rows []string
		for _, c := range list {
			rows = append(rows, fmt.Sprintf("%s\t%s\t%s\t%s\t%s", c.ID, names[c.PrincipalID], c.Kind, c.Audience, c.ClientName))
		}
		return table(i18n.T("ID\tÚČET\tDRUH\tROZHRANÍ\tKLIENT"), rows)
	})
}

func adminConnectionRevoke(ctx context.Context, args []string) error {
	f := newAdminFlags("connection revoke")
	id := f.String("id", "", i18n.T("ID připojení"))
	if err := f.parse(args, "id"); err != nil {
		return err
	}
	return withAccounts(ctx, func(s *identity.Service, _ *pgxpool.Pool) error {
		if err := s.RevokeConnection(ctx, nil, *id); err != nil {
			return err
		}
		return f.done(i18n.T("Připojení odvoláno."))
	})
}

func adminConsent(ctx context.Context, args []string) error {
	f := newAdminFlags("consent")
	space := f.String("space", "", i18n.T("prostor"))
	cloud := f.String("cloud", "", i18n.T("on nebo off"))
	if err := f.parse(args, "space", "cloud"); err != nil {
		return err
	}
	if *cloud != "on" && *cloud != "off" {
		return errors.New(i18n.T("--cloud je on nebo off"))
	}
	return withAccounts(ctx, func(s *identity.Service, _ *pgxpool.Pool) error {
		if err := s.SetCloudConsent(ctx, nil, *space, *cloud == "on"); err != nil {
			return err
		}
		return f.done(i18n.T("Souhlas s cloudovým zpracováním upraven."))
	})
}

func adminOAuthClientCreate(ctx context.Context, args []string) error {
	f := newAdminFlags("oauth-client create")
	name := f.String("name", "", i18n.T("název aplikace"))
	var redirects stringList
	f.Var(&redirects, "redirect-uri", i18n.T("přesná přesměrovací adresa (lze opakovat)"))
	if err := f.parse(args, "name", "redirect-uri"); err != nil {
		return err
	}
	return withAccounts(ctx, func(_ *identity.Service, pool *pgxpool.Pool) error {
		id, secret, err := oauth.CreateClient(ctx, pool, *name, redirects)
		if err != nil {
			return err
		}
		if *f.json {
			return printJSON(map[string]string{"client_id": id, "client_secret": secret})
		}
		fmt.Printf(i18n.T("Client ID: %s\nClient secret (zobrazí se jen teď): %s\n"), id, secret)
		return nil
	})
}

// demoHousehold is entirely fictional.
var demoHousehold = []domain.NewPrincipal{
	{Name: "adam", DisplayName: "Adam", Profile: domain.ProfileAdult, IsOwner: true, HomeRole: domain.RoleHomeAdmin},
	{Name: "eva", DisplayName: "Eva", Profile: domain.ProfileAdult, HomeRole: domain.RoleHomeReader},
	{Name: "matysek", DisplayName: i18n.T("Matýsek"), Profile: domain.ProfileChild, Guardians: []string{"adam", "eva"}},
	{Name: "mikrofon", DisplayName: i18n.T("Mikrofon v kuchyni"), Profile: domain.ProfileVoice},
}

// seedDemo creates whatever is missing and leaves existing accounts alone.
func seedDemo(ctx context.Context, s *identity.Service) ([]domain.Principal, error) {
	existing, err := s.ListPrincipals(ctx, nil)
	if err != nil {
		return nil, err
	}
	byName := map[string]domain.Principal{}
	for _, p := range existing {
		byName[p.Name] = p
	}
	var out []domain.Principal
	for _, in := range demoHousehold {
		p, ok := byName[in.Name]
		if !ok {
			if p, err = s.CreatePrincipal(ctx, nil, in); err != nil {
				return nil, fmt.Errorf(i18n.T("demo účet %s: %w"), in.Name, err)
			}
		}
		out = append(out, p)
	}
	return out, nil
}

func adminDemoSeed(ctx context.Context, args []string) error {
	f := newAdminFlags("demo-seed")
	if err := f.parse(args); err != nil {
		return err
	}
	var l config.Loader
	demo := l.Bool("HUB_DEMO", false)
	if err := l.Err(); err != nil {
		return err
	}
	if !demo {
		return errors.New(i18n.T("demo-seed funguje jen s HUB_DEMO=true"))
	}
	return withAccounts(ctx, func(s *identity.Service, _ *pgxpool.Pool) error {
		people, err := seedDemo(ctx, s)
		if err != nil {
			return err
		}
		return printJSON(map[string]any{"principals": people})
	})
}
