package mcpskills_test

import (
	"path"
	"testing"
	"testing/fstest"

	ext "github.com/modelcontextprotocol/go-sdk/extensions/skills"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rushteam/beauty/contrib/mcpskills"
)

const deploySkill = "---\r\nname: deploy\r\ndescription: Deploy a site.\r\nmetadata:\r\n  owner: web\r\nversion: 2\r\nupdated: 2026-12-01\r\n---\r\n# Deploy\r\n"

func catalog() fstest.MapFS {
	return fstest.MapFS{
		"deploy/SKILL.md":            {Data: []byte(deploySkill)},
		"deploy/references/steps.md": {Data: []byte("1. upload\n")},
		"deploy/assets/logo.bin":     {Data: []byte{0xff, 0xfe, 0x00}},
		"review/SKILL.md":            {Data: []byte("---\nname: review\ndescription: Review a product.\n---\n")},
		"README.md":                  {Data: []byte("ignored: not a skill directory")},
	}
}

func connect(t *testing.T, srv *sdk.Server) *sdk.ClientSession {
	t.Helper()
	serverT, clientT := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(t.Context(), serverT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	client := sdk.NewClient(&sdk.Implementation{Name: "t", Version: "1"}, nil)
	if err := ext.AddMethods(client); err != nil {
		t.Fatal(err)
	}
	cs, err := client.Connect(t.Context(), clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

func TestRegisterServesSkillsAndResources(t *testing.T) {
	opts := &sdk.ServerOptions{}
	mcpskills.Enable()(opts)
	srv := sdk.NewServer(&sdk.Implementation{Name: "skills", Version: "1"}, opts)
	if err := mcpskills.Register(srv, catalog()); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	session := connect(t, srv)

	want := map[string]int{"deploy": 3, "review": 1}
	for entry, err := range ext.List(ctx, session, nil, nil) {
		if err != nil {
			t.Fatal(err)
		}
		name := entry.Frontmatter.Name()
		files, static := entry.Resources.List()
		if !static || len(files) != want[name] {
			t.Fatalf("%s: %d files, static=%t", name, len(files), static)
		}
		delete(want, name)
		got, err := ext.Get(ctx, session, &ext.GetSkillParams{URI: entry.URI})
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			res, err := session.ReadResource(ctx, &sdk.ReadResourceParams{URI: file.URI})
			if err != nil || len(res.Contents) != 1 {
				t.Fatalf("read %s: %v %v", file.URI, res, err)
			}
			c := res.Contents[0]
			content := []byte(c.Text)
			if c.Text == "" {
				content = c.Blob
			}
			if err := ext.VerifyResource(got.Skill, file.URI, content); err != nil {
				t.Fatal(err)
			}
			if wantType := map[string]string{".md": "text/markdown", ".bin": "application/octet-stream"}[path.Ext(file.URI)]; c.MIMEType != wantType {
				t.Fatalf("%s MIME type %q", file.URI, c.MIMEType)
			}
		}
		if name == "deploy" {
			if err := ext.VerifySkillMD(got.Skill, []byte(deploySkill)); err != nil {
				t.Fatal(err)
			}
			if fm := got.Skill.Frontmatter; fm["updated"] != "2026-12-01" || fm["metadata"].(map[string]any)["owner"] != "web" {
				t.Fatalf("frontmatter not normalized like the SDK: %#v", fm)
			}
		}
	}
	if len(want) != 0 {
		t.Fatalf("missing skills: %v", want)
	}
	list, err := session.ListResources(ctx, nil)
	if err != nil || len(list.Resources) != 4 {
		t.Fatalf("plain resource listing: %v %v", list, err)
	}
}

func TestRegisterRejectsInvalidCatalogs(t *testing.T) {
	for name, tc := range map[string]struct {
		fsys fstest.MapFS
		opts []mcpskills.Option
	}{
		"empty":          {fsys: fstest.MapFS{"README.md": {Data: []byte("x")}}},
		"no SKILL.md":    {fsys: fstest.MapFS{"a/notes.md": {Data: []byte("x")}}},
		"no frontmatter": {fsys: fstest.MapFS{"a/SKILL.md": {Data: []byte("# A\n")}}},
		"name mismatch":  {fsys: fstest.MapFS{"a/SKILL.md": {Data: []byte("---\nname: b\ndescription: B\n---\n")}}},
		"no description": {fsys: fstest.MapFS{"a/SKILL.md": {Data: []byte("---\nname: a\n---\n")}}},
		"filtered file": {
			fsys: catalog(),
			opts: []mcpskills.Option{mcpskills.WithFileFilter(func(name string) bool { return path.Ext(name) == ".md" })},
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := sdk.NewServer(&sdk.Implementation{Name: "skills", Version: "1"}, nil)
			if err := mcpskills.Register(srv, tc.fsys, tc.opts...); err == nil {
				t.Fatal("invalid catalog was registered")
			}
		})
	}
}
