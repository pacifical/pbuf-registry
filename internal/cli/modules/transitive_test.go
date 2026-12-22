package modules

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/pbufio/pbuf-registry/gen/pbuf-registry/v1"
	"github.com/pbufio/pbuf-registry/internal/cli/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func protoFile(name string, imports ...string) *v1.ProtoFile {
	content := "syntax = \"proto3\";\n"
	for _, imp := range imports {
		content += "import \"" + imp + "\";\n"
	}
	return &v1.ProtoFile{Filename: name, Content: content}
}

func TestProtoImports(t *testing.T) {
	content := `syntax = "proto3"; import "a/b.proto";
  import public 'c/d.proto' ;
import weak "e/./f.proto"; import "g/h.proto";
// import "line/comment.proto";
/* import "block/comment.proto";
   import "block/comment2.proto"; */
option java_package = "see http://example.com/* not a comment";
import "after/string.proto";
`
	imports, err := protoImports("x.proto", content)
	require.NoError(t, err)
	assert.Equal(t, []string{"a/b.proto", "c/d.proto", "e/f.proto", "g/h.proto", "after/string.proto"}, imports)
}

func TestProtoImportsEditionsAndInvalidFiles(t *testing.T) {
	editions := `edition = "2024";
import "a/b.proto";
import option "options.proto";
message M { string s = 1 [features.field_presence = IMPLICIT]; }
`
	imports, err := protoImports("editions.proto", editions)
	require.NoError(t, err)
	assert.Equal(t, []string{"a/b.proto", "options.proto"}, imports)

	broken := `syntax = "proto3";
import "a/b.proto";
message M { this is not valid }
`
	_, err = protoImports("broken.proto", broken)
	require.Error(t, err)
}

func TestProtoImportsEscapedPaths(t *testing.T) {
	imports, err := protoImports("api.proto", `syntax = "proto3";
import "org/\x6doney.proto";
import 'org/\165nits.proto';`)
	require.NoError(t, err)
	assert.Equal(t, []string{"org/money.proto", "org/units.proto"}, imports)
}

// newTransitiveFixture models a consumer that depends on org/api. org/api exports
// api.proto, which imports org/types; org/types imports org/units. org/api also
// lists org/server-only in its pbuf.yaml (for its own server-side needs), and
// org/server-only depends on org/server-only-dep. Neither is imported by org/api.
func newTransitiveFixture() *fakeRegistryClient {
	return &fakeRegistryClient{
		deps: map[string][]*v1.Dependency{
			"org/api@v1.0.0": {
				{Name: "org/server-only", Tag: "v1.0.0", DependencyType: "direct"},
				{Name: "org/types", Tag: "v1.0.0", DependencyType: "direct"},
				{Name: "org/server-only-dep", Tag: "v1.0.0", DependencyType: "transitive"},
				{Name: "org/units", Tag: "v1.0.0", DependencyType: "transitive"},
			},
		},
		files: map[string][]*v1.ProtoFile{
			"org/api@v1.0.0": {
				protoFile("org/api/v1/api.proto", "org/types/v1/money.proto", "google/protobuf/timestamp.proto"),
			},
			"org/types@v1.0.0": {
				protoFile("org/types/v1/money.proto", "org/units/v1/currency.proto"),
				protoFile("org/types/v1/unused.proto"),
			},
			"org/units@v1.0.0": {
				protoFile("org/units/v1/currency.proto"),
			},
			"org/server-only@v1.0.0": {
				protoFile("org/server-only/v1/settings.proto", "org/server-only-dep/v1/annotations.proto"),
			},
			"org/server-only-dep@v1.0.0": {
				protoFile("org/server-only-dep/v1/annotations.proto"),
			},
		},
	}
}

func transitiveFixtureConfig() *model.Config {
	return &model.Config{
		Name:     "org/app",
		Registry: model.Registry{Addr: "localhost:6777"},
		Modules: []*model.Module{
			{Name: "org/api", Tag: "v1.0.0", OutputFolder: "vendor"},
		},
	}
}

func TestVendorPrunesTransitiveDependenciesByImports(t *testing.T) {
	t.Chdir(t.TempDir())

	require.NoError(t, Vendor(transitiveFixtureConfig(), nil, newTransitiveFixture(), false))

	for _, rel := range []string{
		"vendor/org/api/v1/api.proto",
		"vendor/org/types/v1/money.proto",
		"vendor/org/units/v1/currency.proto",
	} {
		assert.FileExists(t, filepath.FromSlash(rel))
	}
	for _, rel := range []string{
		"vendor/org/types/v1/unused.proto",
		"vendor/org/server-only",
		"vendor/org/server-only-dep",
		"vendor/google",
	} {
		assert.NoFileExists(t, filepath.FromSlash(rel))
		assert.NoDirExists(t, filepath.FromSlash(rel))
	}
}

func TestVendorTransitiveAllKeepsWholeModules(t *testing.T) {
	t.Chdir(t.TempDir())

	require.NoError(t, Vendor(transitiveFixtureConfig(), nil, newTransitiveFixture(), true))

	for _, rel := range []string{
		"vendor/org/types/v1/unused.proto",
		"vendor/org/server-only/v1/settings.proto",
		"vendor/org/server-only-dep/v1/annotations.proto",
	} {
		assert.FileExists(t, filepath.FromSlash(rel))
	}
}

func TestVendorPruneKeepsTransitiveFilesImportedByOwnProtos(t *testing.T) {
	tmp := t.TempDir()
	t.Chdir(tmp)

	require.NoError(t, os.MkdirAll(filepath.Join("api", "app"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join("api", "app", "app.proto"),
		[]byte("syntax = \"proto3\";\nimport \"org/server-only/v1/settings.proto\";\n"), 0o644))

	// no export paths: own protos are found by scanning the workspace
	require.NoError(t, Vendor(transitiveFixtureConfig(), nil, newTransitiveFixture(), false))

	assert.FileExists(t, filepath.Join("vendor", "org", "server-only", "v1", "settings.proto"))
	assert.FileExists(t, filepath.Join("vendor", "org", "server-only-dep", "v1", "annotations.proto"))
}

func TestVendorPruneRespectsDirectModuleSubpath(t *testing.T) {
	t.Chdir(t.TempDir())

	client := newTransitiveFixture()
	client.files["org/api@v1.0.0"] = []*v1.ProtoFile{
		protoFile("org/api/v1/api.proto", "org/types/v1/money.proto"),
		protoFile("org/api/internal/server.proto", "org/server-only/v1/settings.proto"),
	}

	cfg := transitiveFixtureConfig()
	cfg.Modules[0].Path = "org/api/v1"

	require.NoError(t, Vendor(cfg, nil, client, false))

	assert.FileExists(t, filepath.Join("vendor", "api.proto"))
	assert.FileExists(t, filepath.Join("vendor", "org", "types", "v1", "money.proto"))
	assert.NoDirExists(t, filepath.Join("vendor", "org", "server-only"))
}

func TestVendorPruneResolvesFilesPublishedUnderExportDir(t *testing.T) {
	t.Chdir(t.TempDir())

	client := newTransitiveFixture()
	// org/types was pushed with `export.paths: [proto]`, so registry filenames keep that prefix
	client.files["org/types@v1.0.0"] = []*v1.ProtoFile{
		protoFile("proto/org/types/v1/money.proto", "org/units/v1/currency.proto"),
	}

	require.NoError(t, Vendor(transitiveFixtureConfig(), nil, client, false))

	assert.FileExists(t, filepath.Join("vendor", "org", "types", "v1", "money.proto"))
	assert.FileExists(t, filepath.Join("vendor", "org", "units", "v1", "currency.proto"))
}

func TestVendorPruneFallsBackToWholeModulesOnParseError(t *testing.T) {
	t.Chdir(t.TempDir())

	client := newTransitiveFixture()
	client.files["org/types@v1.0.0"] = []*v1.ProtoFile{
		{Filename: "org/types/v1/money.proto", Content: "syntax = \"proto3\";\nmessage M { not valid }\n"},
	}

	require.NoError(t, Vendor(transitiveFixtureConfig(), nil, client, false))

	assert.FileExists(t, filepath.Join("vendor", "org", "server-only", "v1", "settings.proto"))
}

func TestVendorPruneChecksActualDestination(t *testing.T) {
	const money = "org/types/v1/money.proto"
	for _, tc := range []struct {
		name   string
		dir    string
		direct bool
	}{
		{name: "workspace"},
		{name: "export", dir: "api"},
		{name: "other output", dir: "third_party", direct: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			cfg := transitiveFixtureConfig()
			client := newTransitiveFixture()
			if tc.direct {
				cfg.Modules = append(cfg.Modules, &model.Module{Name: "org/local", Tag: "v1.0.0", OutputFolder: tc.dir})
				client.files["org/local@v1.0.0"] = []*v1.ProtoFile{protoFile(money)}
			} else {
				if tc.dir != "" {
					cfg.Export.Paths = []string{tc.dir}
				}
				local := filepath.Join(tc.dir, money)
				require.NoError(t, os.MkdirAll(filepath.Dir(local), 0o755))
				require.NoError(t, os.WriteFile(local, []byte(protoFile(money).Content), 0o644))
			}

			require.NoError(t, Vendor(cfg, nil, client, false))

			assert.FileExists(t, filepath.Join("vendor", money))
			assert.FileExists(t, filepath.Join("vendor", "org/units/v1/currency.proto"))
			assert.NoFileExists(t, filepath.Join("vendor", "org/types/v1/unused.proto"))
		})
	}
}

func TestVendorPruneSkipsPullsWhenImportsAlreadyResolve(t *testing.T) {
	candidates := []*model.Module{{Name: "org/types", Tag: "v1.0.0", OutputFolder: "vendor"}}
	seeds := []string{"org/types/v1/money.proto", "google/protobuf/timestamp.proto"}
	present := map[string]bool{filepath.Join("vendor", seeds[0]): true}

	// No registry client is needed when every import is already available.
	require.NoError(t, vendorImportedFilesInRoot("vendor", candidates, seeds, present, nil, nil))
}

func TestVendorPruneFallsBackInEveryRootOnScanError(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.Mkdir("unreadable", 0o000))
	t.Cleanup(func() { require.NoError(t, os.Chmod("unreadable", 0o700)) })
	if _, err := os.ReadDir("unreadable"); err == nil {
		t.Skip("current user can read directories without permission")
	}

	cfg := transitiveFixtureConfig()
	cfg.Modules = append(cfg.Modules, &model.Module{Name: "org/api", Tag: "v1.0.0", OutputFolder: "third_party"})
	require.NoError(t, Vendor(cfg, nil, newTransitiveFixture(), false))

	for _, root := range []string{"vendor", "third_party"} {
		assert.FileExists(t, filepath.Join(root, "org/types/v1/unused.proto"))
		assert.FileExists(t, filepath.Join(root, "org/server-only/v1/settings.proto"))
	}
}

func TestVendorPruneWarnsOnDuplicateProvider(t *testing.T) {
	t.Chdir(t.TempDir())
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prev) })
	client := newTransitiveFixture()
	const money = "org/types/v1/money.proto"
	client.files["org/units@v1.0.0"] = append(client.files["org/units@v1.0.0"], protoFile(money))

	require.NoError(t, Vendor(transitiveFixtureConfig(), nil, client, false))

	assert.Contains(t, logs.String(), "warning: org/types/v1/money.proto is provided by both org/types and org/units")
	assert.FileExists(t, filepath.Join("vendor", "org/units/v1/currency.proto"))
}

func TestVendorPruneIgnoresAmbiguousSuffixes(t *testing.T) {
	t.Chdir(t.TempDir())

	client := newTransitiveFixture()
	client.files["org/types@v1.0.0"] = []*v1.ProtoFile{
		protoFile("a/org/types/v1/money.proto"),
		protoFile("b/org/types/v1/money.proto"),
	}

	require.NoError(t, Vendor(transitiveFixtureConfig(), nil, client, false))

	assert.NoFileExists(t, filepath.Join("vendor", "org", "types", "v1", "money.proto"))
}

func TestVendorSharedOutputRefreshesWholeModules(t *testing.T) {
	for _, out := range []string{"", ".", "tmp/..", "./api/", "api/deps", "src"} {
		t.Run("out="+out, func(t *testing.T) {
			t.Chdir(t.TempDir())
			cfg, client := transitiveFixtureConfig(), newTransitiveFixture()
			cfg.Modules[0].OutputFolder = out
			cfg.Export.Paths = []string{"api", "src/proto"}
			require.NoError(t, Vendor(cfg, nil, client, false))
			assert.FileExists(t, filepath.Join(out, "org/types/v1/unused.proto"))
			assert.FileExists(t, filepath.Join(out, "org/server-only/v1/settings.proto"))

			const money = "org/types/v1/money.proto"
			file := filepath.Join(out, money)
			require.FileExists(t, file)
			cfg.Modules[0].Tag = "v2.0.0"
			client.files["org/api@v2.0.0"] = client.files["org/api@v1.0.0"]
			client.deps["org/api@v2.0.0"] = []*v1.Dependency{
				{Name: "org/types", Tag: "v2.0.0"},
				{Name: "org/units", Tag: "v2.0.0"},
			}
			updated := protoFile(money, "org/units/v2/unit.proto")
			client.files["org/types@v2.0.0"] = []*v1.ProtoFile{updated}
			client.files["org/units@v2.0.0"] = []*v1.ProtoFile{protoFile("org/units/v2/unit.proto")}
			require.NoError(t, Vendor(cfg, nil, client, false))
			data, err := os.ReadFile(file)
			require.NoError(t, err)
			assert.Equal(t, updated.Content, string(data))
			assert.FileExists(t, filepath.Join(out, "org/units/v2/unit.proto"))
		})
	}
}

func TestVendorResolvesImportPaths(t *testing.T) {
	for _, tc := range []struct {
		name, out, imp, provider, target string
	}{
		{"output prefix", "vendor", "vendor/org/money.proto", "org/money.proto", "vendor/org/money.proto"},
		{"nested prefix", "./deps/vendor", "deps/vendor/org/money.proto", "proto/org/money.proto", "deps/vendor/org/money.proto"},
		{"basename", "vendor", "money.proto", "proto/money.proto", "vendor/money.proto"},
		{"registry path starts with output name", "org", "org/types/money.proto", "org/types/money.proto", "org/org/types/money.proto"},
		{"prefix boundary", "vendor", "vendor2/money.proto", "vendor2/money.proto", "vendor/vendor2/money.proto"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			cfg, client := transitiveFixtureConfig(), newTransitiveFixture()
			cfg.Modules[0].OutputFolder = tc.out
			client.files["org/api@v1.0.0"] = []*v1.ProtoFile{protoFile("api.proto")}
			client.files["org/types@v1.0.0"] = []*v1.ProtoFile{protoFile(tc.provider, "org/units/v1/currency.proto")}
			require.NoError(t, os.WriteFile("app.proto", []byte(protoFile("app.proto", tc.imp).Content), 0o644))
			require.NoError(t, Vendor(cfg, nil, client, false))
			assert.FileExists(t, filepath.FromSlash(tc.target))
			assert.FileExists(t, filepath.Join(tc.out, "org/units/v1/currency.proto"))
			if !strings.HasPrefix(tc.target, filepath.ToSlash(filepath.Join(tc.out, tc.out))+"/") {
				assert.NoDirExists(t, filepath.Join(tc.out, tc.out))
			}
		})
	}
}

func TestVendorFallbackDoesNotWriteShortenedPaths(t *testing.T) {
	t.Chdir(t.TempDir())
	client := newTransitiveFixture()
	client.files["org/types@v1.0.0"][0].Filename = "proto/org/types/v1/money.proto"
	client.files["org/units@v1.0.0"][0].Content = "message Broken {"
	require.NoError(t, Vendor(transitiveFixtureConfig(), nil, client, false))
	assert.FileExists(t, filepath.FromSlash("vendor/proto/org/types/v1/money.proto"))
	assert.NoFileExists(t, filepath.FromSlash("vendor/org/types/v1/money.proto"))

	cfg := transitiveFixtureConfig()
	cfg.Modules[0].OutputFolder = "all"
	require.NoError(t, Vendor(cfg, nil, client, true))
	expected, err := ownProtoFiles(map[string]bool{"vendor": true})
	require.NoError(t, err)
	actual, err := ownProtoFiles(map[string]bool{"all": true})
	require.NoError(t, err)
	require.Len(t, actual, len(expected))
	for _, file := range expected {
		rel, err := filepath.Rel("all", file)
		require.NoError(t, err)
		want, err := os.ReadFile(file)
		require.NoError(t, err)
		got, err := os.ReadFile(filepath.Join("vendor", rel))
		require.NoError(t, err)
		assert.Equal(t, want, got, rel)
	}
}

func TestVendorPruneBasenamePrecedence(t *testing.T) {
	for _, exact := range []bool{false, true} {
		name := "ambiguous"
		if exact {
			name = "exact"
		}
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			client := newTransitiveFixture()
			client.files["org/api@v1.0.0"] = []*v1.ProtoFile{protoFile("api.proto", "money.proto")}
			client.files["org/types@v1.0.0"] = []*v1.ProtoFile{protoFile("a/money.proto"), protoFile("b/money.proto")}
			if exact {
				client.files["org/types@v1.0.0"] = append(client.files["org/types@v1.0.0"], protoFile("money.proto", "org/units/v1/currency.proto"))
			}
			require.NoError(t, Vendor(transitiveFixtureConfig(), nil, client, false))
			if exact {
				assert.FileExists(t, filepath.Join("vendor", "money.proto"))
				assert.FileExists(t, filepath.Join("vendor", "org/units/v1/currency.proto"))
			} else {
				assert.NoFileExists(t, filepath.Join("vendor", "money.proto"))
			}
		})
	}
}

func TestVendorChoosesPruningPerOutput(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg := transitiveFixtureConfig()
	cfg.Export.Paths = []string{"vendor-src"}
	cfg.Modules = append(cfg.Modules, &model.Module{Name: "org/api", Tag: "v1.0.0", OutputFolder: "vendor-src"})

	require.NoError(t, Vendor(cfg, nil, newTransitiveFixture(), false))

	for _, root := range []string{"vendor", "vendor-src"} {
		assert.FileExists(t, filepath.Join(root, "org/types/v1/money.proto"))
	}
	assert.NoFileExists(t, filepath.Join("vendor", "org/types/v1/unused.proto"))
	assert.FileExists(t, filepath.Join("vendor-src", "org/types/v1/unused.proto"))
}

func TestVendorPrunesDirectImportsPerOutput(t *testing.T) {
	t.Chdir(t.TempDir())
	cfg, client := transitiveFixtureConfig(), newTransitiveFixture()
	cfg.Modules = append(cfg.Modules, &model.Module{Name: "org/other", Tag: "v1.0.0", OutputFolder: "other"})
	client.deps["org/other@v1.0.0"] = client.deps["org/api@v1.0.0"]
	client.files["org/other@v1.0.0"] = []*v1.ProtoFile{
		protoFile("other.proto", "org/types/v1/unused.proto", "vendor/org/server-only/v1/settings.proto"),
	}

	require.NoError(t, Vendor(cfg, nil, client, false))

	assert.FileExists(t, "vendor/org/types/v1/money.proto")
	assert.FileExists(t, "vendor/org/server-only/v1/settings.proto")
	assert.NoFileExists(t, "vendor/org/types/v1/unused.proto")
	assert.FileExists(t, "other/org/types/v1/unused.proto")
	assert.NoFileExists(t, "other/org/types/v1/money.proto")
	assert.NoFileExists(t, "other/org/server-only/v1/settings.proto")
}
