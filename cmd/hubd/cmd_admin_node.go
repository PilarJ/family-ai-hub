package main

import (
	"context"
	"fmt"
	"strings"

	"familyhub/internal/domain"
	"familyhub/internal/i18n"
	"familyhub/internal/tasks"
)

func init() {
	adminCommands["node create"] = adminNodeCreate
	adminCommands["node list"] = adminNodeList
	adminCommands["node revoke"] = adminNodeRevoke
}

func withNodes(ctx context.Context, fn func(domain.NodeAdmin) error) error {
	pool, err := openPool(ctx)
	if err != nil {
		return err
	}
	defer pool.Close()
	return fn(tasks.New(tasks.Config{Pool: pool}))
}

func adminNodeCreate(ctx context.Context, args []string) error {
	f := newAdminFlags("node create")
	name := f.String("name", "", i18n.T("název uzlu"))
	kind := f.String("kind", "", i18n.T("simulator, ha_bridge, studio, applier nebo work"))
	engine := f.String("engine", "", i18n.T("local nebo cloud (kam odchází obsah); povinné"))
	var queues, projects stringList
	f.Var(&queues, "queues", i18n.T("fronty oddělené čárkou"))
	f.Var(&projects, "projects", i18n.T("povolené projekty oddělené čárkou"))
	if err := f.parse(args, "name", "kind", "engine", "queues"); err != nil {
		return err
	}
	// The operation follows from the kind: only the applier deploys.
	operation := domain.OpPropose
	if *kind == "applier" {
		operation = domain.OpApply
	}
	return withNodes(ctx, func(nodes domain.NodeAdmin) error {
		n, token, err := nodes.CreateNode(ctx, domain.Node{
			Name: *name, Kind: *kind, Engine: domain.Engine(*engine), Queues: queues,
			Operations: []domain.Operation{operation}, Projects: projects,
		})
		if err != nil {
			return err
		}
		if *f.json {
			return printJSON(map[string]any{"node": n, "token": token})
		}
		fmt.Printf(i18n.T("Uzel %s vytvořen. Token (zobrazí se jen teď):\n%s\n"), n.Name, token)
		return nil
	})
}

func adminNodeList(ctx context.Context, args []string) error {
	f := newAdminFlags("node list")
	if err := f.parse(args); err != nil {
		return err
	}
	return withTasks(ctx, func(s *tasks.Service) error {
		list, err := s.ListNodes(ctx)
		if err != nil {
			return err
		}
		if *f.json {
			return printJSON(list)
		}
		var rows []string
		for _, n := range list {
			state := i18n.T("nedostupný")
			switch {
			case n.RevokedAt != nil:
				state = i18n.T("odvolaný")
			case n.Problem != "":
				state = i18n.T("problém: ") + n.Problem
			case n.Online:
				state = i18n.T("dostupný")
			}
			rows = append(rows, fmt.Sprintf("%s\t%s\t%s\t%s\t%s", n.Name, n.Kind, n.Engine, strings.Join(n.Queues, ","), state))
		}
		return table(i18n.T("NÁZEV\tDRUH\tZPRACOVÁNÍ\tFRONTY\tSTAV"), rows)
	})
}

func adminNodeRevoke(ctx context.Context, args []string) error {
	f := newAdminFlags("node revoke")
	name := f.String("name", "", i18n.T("název uzlu"))
	if err := f.parse(args, "name"); err != nil {
		return err
	}
	return withNodes(ctx, func(nodes domain.NodeAdmin) error {
		if err := nodes.RevokeNode(ctx, *name); err != nil {
			return err
		}
		return f.done(i18n.T("Uzel odvolán."))
	})
}
