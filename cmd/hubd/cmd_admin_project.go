package main

import (
	"context"
	"fmt"

	"familyhub/internal/i18n"
	"familyhub/internal/tasks"
)

func init() {
	adminCommands["project grant"] = adminProjectChange("grant", i18n.T("Projekt přidělen."), (*tasks.Service).GrantProject)
	adminCommands["project revoke"] = adminProjectChange("revoke", i18n.T("Projekt odebrán."), (*tasks.Service).RevokeProject)
	adminCommands["project list"] = adminProjectList
}

func withTasks(ctx context.Context, fn func(*tasks.Service) error) error {
	pool, err := openPool(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	return fn(tasks.New(tasks.Config{Pool: pool}))
}

func adminProjectChange(verb, message string, change func(*tasks.Service, context.Context, string, string) error) func(context.Context, []string) error {
	return func(ctx context.Context, args []string) error {
		f := newAdminFlags("project " + verb)
		principal := f.String("principal", "", i18n.T("účet"))
		project := f.String("project", "", i18n.T("název projektu, jak ho nabízí uzel"))
		if err := f.parse(args, "principal", "project"); err != nil {
			return err
		}
		return withTasks(ctx, func(s *tasks.Service) error {
			if err := change(s, ctx, *principal, *project); err != nil {
				return err
			}
			return f.done(message)
		})
	}
}

func adminProjectList(ctx context.Context, args []string) error {
	f := newAdminFlags("project list")
	principal := f.String("principal", "", i18n.T("jen tento účet"))
	if err := f.parse(args); err != nil {
		return err
	}
	return withTasks(ctx, func(s *tasks.Service) error {
		list, err := s.ListProjectGrants(ctx, *principal)
		if err != nil {
			return err
		}
		if *f.json {
			return printJSON(list)
		}
		var rows []string
		for _, g := range list {
			state := i18n.T("platí")
			if g.RevokedAt != nil {
				state = i18n.T("odebráno")
			}
			rows = append(rows, fmt.Sprintf("%s\t%s\t%s", g.Principal, g.Project, state))
		}
		return table(i18n.T("ÚČET\tPROJEKT\tSTAV"), rows)
	})
}
