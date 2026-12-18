package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	v1 "github.com/authzed/authzed-go/proto/authzed/api/v1"
	"github.com/authzed/spicedb/pkg/genutil/mapz"
	"github.com/authzed/spicedb/pkg/schemadsl/compiler"
	"github.com/authzed/spicedb/pkg/tuple"

	"github.com/authzed/zed/internal/client"
	"github.com/authzed/zed/internal/console"
	"github.com/authzed/zed/internal/storage"
	"github.com/authzed/zed/internal/zedtesting"
	"github.com/authzed/zed/pkg/backupformat"
)

func init() {
	zerolog.SetGlobalLevel(zerolog.Disabled)
}

const testSchema = `definition test/resource {
	relation reader: test/user
}

definition test/user {}`

var testRelationships = []string{
	`test/resource:1#reader@test/user:1`,
	`test/resource:2#reader@test/user:2`,
	`test/resource:3#reader@test/user:3`,
}

func TestFilterSchemaDefs(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name         string
		inputSchema  string
		inputPrefix  string
		outputSchema string
		err          string
	}{
		{
			name:         "empty schema returns as is",
			inputSchema:  "",
			inputPrefix:  "",
			outputSchema: "",
			err:          "",
		},
		{
			name:         "no input prefix matches everything",
			inputSchema:  "definition test {}",
			inputPrefix:  "",
			outputSchema: "definition test {}",
			err:          "",
		},
		{
			name:         "filter over schema without prefix filters everything",
			inputSchema:  "definition test {}",
			inputPrefix:  "myprefix",
			outputSchema: "",
			err:          "filtered all definitions from schema",
		},
		{
			name:         "filter over schema with same prefix returns schema as is",
			inputSchema:  "definition myprefix/test {}\n\ndefinition myprefix/test2 {}",
			inputPrefix:  "myprefix",
			outputSchema: "definition myprefix/test {}\n\ndefinition myprefix/test2 {}",
			err:          "",
		},
		{
			name:         "filter over schema with different prefixes filters non matching namespaces",
			inputSchema:  "definition myprefix/test {}\n\ndefinition myprefix2/test2 {}",
			inputPrefix:  "myprefix",
			outputSchema: "definition myprefix/test {}",
			err:          "",
		},
		{
			name:         "filter over schema caveats with same prefixes returns as is",
			inputSchema:  "caveat myprefix/one(a int) {\n\ta == 1\n}",
			inputPrefix:  "myprefix",
			outputSchema: "caveat myprefix/one(a int) {\n\ta == 1\n}",
			err:          "",
		},
		{
			name:         "filter over unprefixed schema caveats with a prefix filters out",
			inputSchema:  "caveat one(a int) {\n\ta == 1\n}",
			inputPrefix:  "myprefix",
			outputSchema: "",
			err:          "filtered all definitions from schema",
		},
		{
			name:         "filter over schema mixed prefixed/unprefixed caveats filters out",
			inputSchema:  "caveat one(a int) {\n\ta == 1\n}\n\ncaveat myprefix/two(a int) {\n\ta == 2\n}",
			inputPrefix:  "myprefix",
			outputSchema: "caveat myprefix/two(a int) {\n\ta == 2\n}",
			err:          "",
		},
		{
			name:         "filter over schema namespaces and caveats with same prefixes returns as is",
			inputSchema:  "definition myprefix/test {}\n\ncaveat myprefix/one(a int) {\n\ta == 1\n}",
			inputPrefix:  "myprefix",
			outputSchema: "definition myprefix/test {}\n\ncaveat myprefix/one(a int) {\n\ta == 1\n}",
			err:          "",
		},
		{
			name:         "fails on invalid schema",
			inputSchema:  "definition a/test {}\n\ncaveat a/one(a int) {\n\ta == 1\n}",
			inputPrefix:  "a",
			outputSchema: "definition a/test {}\n\ncaveat a/one(a int) {\n\ta == 1\n}",
			err:          "does not match regex pattern",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt := tt
			t.Parallel()

			outputSchema, err := (&backupformat.PrefixFilterer{Prefix: tt.inputPrefix}).RewriteSchema(t.Context(), tt.inputSchema)
			if tt.err != "" {
				require.ErrorContains(t, err, tt.err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.outputSchema, outputSchema)
			}
		})
	}
}

func TestBackupParseRelsCmdFunc(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name          string
		filter        string
		schema        string
		relationships []string
		output        []string
		err           string
	}{
		{
			name:          "basic test",
			filter:        "test",
			schema:        testSchema,
			relationships: testRelationships,
			output:        mapRelationshipTuplesToCLIOutput(t, testRelationships),
		},
		{
			name:          "filters out",
			filter:        "test",
			schema:        testSchema,
			relationships: append([]string{"foo/user:0#reader@foo/resource:0"}, testRelationships...),
			output:        mapRelationshipTuplesToCLIOutput(t, testRelationships),
		},
		{
			name:          "allows empty backup",
			filter:        "test",
			schema:        testSchema,
			relationships: nil,
			output:        nil,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt := tt
			t.Parallel()

			cmd := zedtesting.CreateTestCobraCommandWithFlagValue(
				t,
				zedtesting.StringToStringFlag{FlagName: "prefix-replacements"},
				zedtesting.StringFlag{FlagName: "prefix-filter", FlagValue: tt.filter},
				zedtesting.BoolFlag{FlagName: "rewrite-legacy"},
			)
			backupName := createTestBackup(t, cmd, tt.schema, tt.relationships)
			f, err := os.CreateTemp(t.TempDir(), "parse-output")
			require.NoError(t, err)
			t.Cleanup(func() {
				_ = f.Close()
			})

			err = backupParseRelsCmdFunc(cmd, f, []string{backupName})
			require.NoError(t, err)

			lines := readLines(t, f.Name())
			require.Equal(t, tt.output, lines)
		})
	}
}

func TestBackupParseRevisionCmdFunc(t *testing.T) {
	t.Parallel()
	cmd := zedtesting.CreateTestCobraCommandWithFlagValue(t)
	backupName := createTestBackup(t, cmd, testSchema, testRelationships)
	f, err := os.CreateTemp(t.TempDir(), "parse-output")
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = f.Close()
	})

	err = backupParseRevisionCmdFunc(cmd, f, []string{backupName})
	require.NoError(t, err)

	lines := readLines(t, f.Name())
	require.Equal(t, []string{"test"}, lines)
}

func TestBackupParseSchemaCmdFunc(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name          string
		filter        string
		rewriteLegacy bool
		schema        string
		output        []string
		err           string
	}{
		{
			name:   "basic schema test",
			filter: "test",
			schema: testSchema,
			output: strings.Split(testSchema, "\n"),
		},
		{
			name:   "filters schema definitions",
			filter: "test",
			schema: "definition test/user {}\n\ndefinition foo/user {}",
			output: []string{"definition test/user {}"},
		},
		{
			name:          "rewrites short relations",
			filter:        "",
			rewriteLegacy: true,
			schema:        "definition user {relation aa: user}",
			output:        []string{"definition user {", "/* deleted short relation name */"},
		},
		{
			name:          "rewrites legacy missing allowed types",
			filter:        "",
			rewriteLegacy: true,
			schema:        "definition user { relation foo /* missing allowed types */}",
			output:        []string{"definition user {", "/* deleted missing allowed type error */"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tt := tt
			t.Parallel()

			cmd := zedtesting.CreateTestCobraCommandWithFlagValue(t,
				zedtesting.StringToStringFlag{FlagName: "prefix-replacements"},
				zedtesting.StringFlag{FlagName: "prefix-filter", FlagValue: tt.filter},
				zedtesting.BoolFlag{FlagName: "rewrite-legacy", FlagValue: tt.rewriteLegacy})
			backupName := createTestBackup(t, cmd, tt.schema, nil)
			f, err := os.CreateTemp(t.TempDir(), "parse-output")
			require.NoError(t, err)
			t.Cleanup(func() {
				_ = f.Close()
			})

			err = backupParseSchemaCmdFunc(cmd, f, []string{backupName})
			require.NoError(t, err)

			lines := readLines(t, f.Name())
			require.Equal(t, tt.output, lines)
		})
	}
}

func TestBackupCreateCmdFunc(t *testing.T) {
	cmd := zedtesting.CreateTestCobraCommandWithFlagValue(t,
		zedtesting.StringToStringFlag{FlagName: "prefix-replacements"},
		zedtesting.StringFlag{FlagName: "prefix-filter"},
		zedtesting.BoolFlag{FlagName: "rewrite-legacy"},
		zedtesting.UintFlag32{FlagName: "page-limit"},
		zedtesting.StringFlag{FlagName: "token"},
		zedtesting.StringFlag{FlagName: "certificate-path"},
		zedtesting.StringFlag{FlagName: "endpoint"},
		zedtesting.BoolFlag{FlagName: "insecure"},
		zedtesting.BoolFlag{FlagName: "no-verify-ca"})

	ctx := t.Context()
	srv := zedtesting.NewTestServer(ctx, t)
	go func() {
		// NOTE: we don't assert anything about the error
		// here because there isn't a good time or place to do so.
		_ = srv.Run(ctx)
	}()
	conn, err := srv.NewClient()
	require.NoError(t, err)

	originalClient := client.NewClient
	t.Cleanup(func() {
		client.NewClient = originalClient
	})

	client.NewClient = zedtesting.ClientFromConn(conn)

	c, err := zedtesting.ClientFromConn(conn)(cmd)
	require.NoError(t, err)

	_, err = c.WriteSchema(ctx, &v1.WriteSchemaRequest{Schema: testSchema})
	require.NoError(t, err)

	update := &v1.WriteRelationshipsRequest{}
	testRel := "test/resource:1#reader@test/user:%d"
	expectedRels := make([]string, 0, 100)
	for i := range 100 {
		relString := fmt.Sprintf(testRel, i)
		update.Updates = append(update.Updates, &v1.RelationshipUpdate{
			Operation:    v1.RelationshipUpdate_OPERATION_TOUCH,
			Relationship: tuple.MustParseV1Rel(relString),
		})
		expectedRels = append(expectedRels, relString)
	}
	resp, err := c.WriteRelationships(ctx, update)
	require.NoError(t, err)

	t.Run("successful backup", func(t *testing.T) {
		f := filepath.Join(t.TempDir(), uuid.NewString())
		err = backupCreateCmdFunc(cmd, []string{f})
		require.NoError(t, err)

		validateBackup(t, f, testSchema, resp.WrittenAt, expectedRels)
		// validate progress file is deleted after successful backup
		require.NoFileExists(t, f+".bak")
	})

	t.Run("fails if backup without progress file exists", func(t *testing.T) {
		tempFile := filepath.Join(t.TempDir(), uuid.NewString())
		f, err := os.Create(tempFile)
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = f.Close()
		})

		err = backupCreateCmdFunc(cmd, []string{tempFile})
		require.ErrorContains(t, err, "already exists")
	})

	t.Run("derives backup file name from context if not provided", func(t *testing.T) {
		ds := client.DefaultStorage
		t.Cleanup(func() {
			client.DefaultStorage = ds
		})

		cfg := storage.Config{CurrentToken: "my-test"}
		cfgBytes, err := json.Marshal(cfg)
		require.NoError(t, err)

		testContextPath := filepath.Join(t.TempDir(), "config.json")
		err = os.WriteFile(testContextPath, cfgBytes, 0o600)
		require.NoError(t, err)

		// Switch into a temp directory so the default backup is created
		// there instead of leaving a file behind in the working directory.
		tempDir := t.TempDir()
		originalWd, err := os.Getwd()
		require.NoError(t, err)
		require.NoError(t, os.Chdir(tempDir))
		t.Cleanup(func() {
			_ = os.Chdir(originalWd)
		})

		name := uuid.NewString()
		client.DefaultStorage = func() (storage.ConfigStore, storage.SecretStore) {
			return &testConfigStore{currentToken: name},
				&testSecretStore{token: storage.Token{Name: name}}
		}
		err = backupCreateCmdFunc(cmd, nil)
		require.NoError(t, err)

		// Use os.Getwd to capture the path as the command would resolve it,
		// since on some platforms the temp dir may be reached via a symlink.
		actualWd, err := os.Getwd()
		require.NoError(t, err)
		expectedBackupFile := filepath.Join(actualWd, name+".zedbackup")
		require.FileExists(t, expectedBackupFile)
		validateBackup(t, expectedBackupFile, testSchema, resp.WrittenAt, expectedRels)
	})

	t.Run("truncates progress marker if it existed but backup did not", func(t *testing.T) {
		streamClient, err := c.ExportBulkRelationships(ctx, &v1.ExportBulkRelationshipsRequest{
			Consistency: &v1.Consistency{
				Requirement: &v1.Consistency_AtExactSnapshot{
					AtExactSnapshot: resp.WrittenAt,
				},
			},
			OptionalLimit: 1,
		})
		require.NoError(t, err)

		streamResp, err := streamClient.Recv()
		require.NoError(t, err)
		_ = streamClient.CloseSend()

		f := filepath.Join(t.TempDir(), uuid.NewString())
		lockFileName := f + ".lock"
		err = os.WriteFile(lockFileName, []byte(streamResp.AfterResultCursor.Token), 0o600)
		require.NoError(t, err)

		err = backupCreateCmdFunc(cmd, []string{f})
		require.NoError(t, err)

		// we know it did its work because it imported the 100 relationships regardless of the progress file
		validateBackup(t, f, testSchema, resp.WrittenAt, expectedRels)
		require.NoFileExists(t, lockFileName)
	})

	t.Run("resumes backup if marker file exists", func(t *testing.T) {
		streamClient, err := c.ExportBulkRelationships(ctx, &v1.ExportBulkRelationshipsRequest{
			Consistency: &v1.Consistency{
				Requirement: &v1.Consistency_AtExactSnapshot{
					AtExactSnapshot: resp.WrittenAt,
				},
			},
			OptionalLimit: 90,
		})
		require.NoError(t, err)

		streamResp, err := streamClient.Recv()
		require.NoError(t, err)
		_ = streamClient.CloseSend()

		f := filepath.Join(t.TempDir(), uuid.NewString())

		// do an initial backup to have the OCF metadata in place, it will also import the 100 rels
		err = backupCreateCmdFunc(cmd, []string{f})
		require.NoError(t, err)
		require.FileExists(t, f)

		lockFileName := f + ".lock"
		err = os.WriteFile(lockFileName, []byte(streamResp.AfterResultCursor.Token), 0o600)
		require.NoError(t, err)

		// run backup again, this time with an existing backup file and progress file
		err = backupCreateCmdFunc(cmd, []string{f})
		require.NoError(t, err)
		require.NoFileExists(t, lockFileName)

		// we know it did its work because we created a progress file at relationship 90, so we will get
		// a backup with 100 rels from the original import + the last 10 rels repeated again (110 in total)
		validateBackupWithFunc(t, f, testSchema, resp.WrittenAt, expectedRels, func(t testing.TB, expected, received []string) {
			require.Len(t, received, 110)
			receivedSet := mapz.NewSet(received...)
			expectedSet := mapz.NewSet(expected...)

			require.Equal(t, 100, receivedSet.Len())
			require.True(t, receivedSet.Equal(expectedSet))

			for i, s := range received[100:] {
				require.Equal(t, fmt.Sprintf(testRel, i+90), s)
			}
		})
	})
}

type testConfigStore struct {
	storage.ConfigStore
	currentToken string
}

func (tcs testConfigStore) Get() (storage.Config, error) {
	return storage.Config{CurrentToken: tcs.currentToken}, nil
}

func (tcs testConfigStore) Exists() (bool, error) {
	return true, nil
}

type testSecretStore struct {
	storage.SecretStore
	token storage.Token
}

func (tss testSecretStore) Get() (storage.Secrets, error) {
	return storage.Secrets{Tokens: []storage.Token{tss.token}}, nil
}

func validateBackup(t testing.TB, backupFileName string, schema string, token *v1.ZedToken, expected []string) {
	t.Helper()

	validateBackupWithFunc(t, backupFileName, schema, token, expected, func(t testing.TB, expected, received []string) {
		require.ElementsMatch(t, expected, received)
	})
}

func validateBackupWithFunc(t testing.TB, backupFileName, schema string, token *v1.ZedToken, expected []string,
	validateRels func(t testing.TB, expected, received []string),
) {
	t.Helper()

	d, closer, err := decoderFromArgs(nil, backupFileName)
	require.NoError(t, err)
	t.Cleanup(func() {
		if closer, ok := d.(io.Closer); ok {
			closer.Close()
		}
		_ = closer.Close()
	})

	decodedSchema, err := d.Schema(t.Context())
	require.NoError(t, err)
	require.Equal(t, schema, decodedSchema)

	decodedZedtoken, err := d.ZedToken()
	require.NoError(t, err)
	require.Equal(t, token.Token, decodedZedtoken.Token)

	var received []string
	for {
		rel, err := d.Next()
		if rel == nil {
			break
		}

		require.NoError(t, err)
		received = append(received, tuple.MustV1StringRelationship(rel))
	}

	validateRels(t, expected, received)
}

func TestBackupRestoreCmdFunc(t *testing.T) {
	cmd := zedtesting.CreateTestCobraCommandWithFlagValue(
		t,
		zedtesting.StringToStringFlag{FlagName: "prefix-replacements"},
		zedtesting.StringFlag{FlagName: "prefix-filter", FlagValue: "test"},
		zedtesting.BoolFlag{FlagName: "rewrite-legacy"},
		zedtesting.StringFlag{FlagName: "conflict-strategy", FlagValue: "fail"},
		zedtesting.BoolFlag{FlagName: "disable-retries"},
		zedtesting.UintFlag{FlagName: "batch-size", FlagValue: 100},
		zedtesting.UintFlag{FlagName: "batches-per-transaction", FlagValue: 10},
		zedtesting.DurationFlag{FlagName: "request-timeout"},
	)
	backupName := createTestBackup(t, cmd, testSchema, testRelationships)

	ctx := t.Context()
	srv := zedtesting.NewTestServer(ctx, t)
	go func() {
		// NOTE: we don't assert anything about the error
		// here because there isn't a good time or place to do so.
		_ = srv.Run(ctx)
	}()
	conn, err := srv.NewClient()
	require.NoError(t, err)

	originalClient := client.NewClient
	defer func() {
		client.NewClient = originalClient
	}()

	client.NewClient = zedtesting.ClientFromConn(conn)

	c, err := zedtesting.ClientFromConn(conn)(cmd)
	require.NoError(t, err)
	err = backupRestoreCmdFunc(cmd, []string{backupName})
	require.NoError(t, err)

	resp, err := c.ReadSchema(ctx, &v1.ReadSchemaRequest{})
	require.NoError(t, err)
	require.Equal(t, testSchema, resp.SchemaText)

	rrCli, err := c.ReadRelationships(ctx, &v1.ReadRelationshipsRequest{
		Consistency: &v1.Consistency{
			Requirement: &v1.Consistency_FullyConsistent{
				FullyConsistent: true,
			},
		},
		RelationshipFilter: &v1.RelationshipFilter{
			ResourceType: "test/resource",
		},
	})
	require.NoError(t, err)

	rrResp, err := rrCli.Recv()
	require.NoError(t, err)

	require.NoError(t, rrCli.CloseSend())
	require.Equal(t, "test/resource:1#reader@test/user:1", tuple.MustV1StringRelationship(rrResp.Relationship))
}

func TestPrintBackupFileLocation(t *testing.T) {
	previous := console.Errorf
	t.Cleanup(func() {
		console.Errorf = previous
	})

	t.Run("does not print when destination is stdout", func(t *testing.T) {
		var captured strings.Builder
		console.Errorf = func(format string, a ...any) {
			fmt.Fprintf(&captured, format, a...)
		}

		printBackupFileLocation("-")
		require.Empty(t, captured.String())
	})

	t.Run("prints absolute path for relative filename", func(t *testing.T) {
		var captured strings.Builder
		console.Errorf = func(format string, a ...any) {
			fmt.Fprintf(&captured, format, a...)
		}

		printBackupFileLocation("backup.zedbackup")

		wd, err := os.Getwd()
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("Backup written to %s\n", filepath.Join(wd, "backup.zedbackup")), captured.String())
	})

	t.Run("prints absolute path as-is when already absolute", func(t *testing.T) {
		var captured strings.Builder
		console.Errorf = func(format string, a ...any) {
			fmt.Fprintf(&captured, format, a...)
		}

		abs := filepath.Join(t.TempDir(), "backup.zedbackup")
		printBackupFileLocation(abs)
		require.Equal(t, fmt.Sprintf("Backup written to %s\n", abs), captured.String())
	})
}

func TestAddSizeErrInfo(t *testing.T) {
	tcs := []struct {
		name          string
		err           error
		expectedError string
	}{
		{
			name:          "error is nil",
			err:           nil,
			expectedError: "",
		},
		{
			name:          "error is not a size error",
			err:           errors.New("some error"),
			expectedError: "some error",
		},
		{
			name:          "error has correct code, wrong message",
			err:           status.New(codes.ResourceExhausted, "foobar").Err(),
			expectedError: "foobar",
		},
		{
			name:          "error has correct message, wrong code",
			err:           status.New(codes.Unauthenticated, "received message larger than max").Err(),
			expectedError: "received message larger than max",
		},
		{
			name:          "error has correct code and message",
			err:           status.New(codes.ResourceExhausted, "received message larger than max").Err(),
			expectedError: "set flag --max-message-size=bytecounthere",
		},
		{
			name:          "error has correct code and message with additional info",
			err:           status.New(codes.ResourceExhausted, "received message larger than max (1234 vs. 45)").Err(),
			expectedError: "set flag --max-message-size=2468",
		},
	}

	for _, tc := range tcs {
		t.Run(tc.name, func(t *testing.T) {
			err := addSizeErrInfo(tc.err)
			if tc.expectedError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.expectedError)
			}
		})
	}
}

func TestBackupCreateImplRecoversFromRetryableErrors(t *testing.T) {
	firstRels := []*v1.Relationship{{
		Resource: &v1.ObjectReference{ObjectType: "resource", ObjectId: "foo"},
		Relation: "view",
		Subject: &v1.SubjectReference{
			Object: &v1.ObjectReference{ObjectType: "user", ObjectId: "jim"},
		},
	}}
	cursor := &v1.Cursor{Token: "a token"}
	secondRels := []*v1.Relationship{{
		Resource: &v1.ObjectReference{ObjectType: "resource", ObjectId: "bar"},
		Relation: "view",
		Subject: &v1.SubjectReference{
			Object: &v1.ObjectReference{ObjectType: "user", ObjectId: "jim"},
		},
	}}
	mockClient := &mockClientForBackup{
		t: t,
		schemaCalls: []func() (*v1.ReadSchemaResponse, error){
			func() (*v1.ReadSchemaResponse, error) {
				return &v1.ReadSchemaResponse{
					ReadAt: &v1.ZedToken{Token: "init"},
				}, nil
			},
		},
		recvCalls: []func() (*v1.ExportBulkRelationshipsResponse, error){
			func() (*v1.ExportBulkRelationshipsResponse, error) {
				return &v1.ExportBulkRelationshipsResponse{
					Relationships: firstRels,
					// Need to test that this cursor is supplied
					AfterResultCursor: cursor,
				}, nil
			},
			func() (*v1.ExportBulkRelationshipsResponse, error) {
				// Return a retryable error
				return nil, status.Error(codes.Unavailable, "i fell over")
			},
			func() (*v1.ExportBulkRelationshipsResponse, error) {
				return &v1.ExportBulkRelationshipsResponse{
					Relationships: secondRels,
					AfterResultCursor: &v1.Cursor{
						Token: "some other token",
					},
				}, nil
			},
		},
		exportCalls: []func(t *testing.T, req *v1.ExportBulkRelationshipsRequest){
			// Initial request
			func(_ *testing.T, _ *v1.ExportBulkRelationshipsRequest) {},
			// The retried request - asserting that it's called with the cursor
			func(t *testing.T, req *v1.ExportBulkRelationshipsRequest) {
				require.NotNil(t, req)
				require.NotNil(t, req.OptionalCursor, "cursor should be set on retry")
				require.Equal(t, req.OptionalCursor.Token, cursor.Token, "cursor token does not match expected, got %s", req.OptionalCursor.Token)
			},
		},
	}

	encoder := &backupformat.MockEncoder{}

	err := backupCreateImpl(t.Context(), mockClient, encoder, "", 0)
	require.NoError(t, err)

	require.True(t, encoder.Complete, "expecting encoder to be marked complete")
	require.Len(t, encoder.Relationships, 2, "expecting two rels in the realized list")
	require.Equal(t, "foo", encoder.Relationships[0].Resource.ObjectId)
	require.Equal(t, "bar", encoder.Relationships[1].Resource.ObjectId)

	mockClient.assertAllRecvCalls()
}

var errStreamReset = status.Error(codes.Internal, "stream terminated by RST_STREAM with error code: NO_ERROR")

func streamReset() (*v1.ExportBulkRelationshipsResponse, error) {
	return nil, errStreamReset
}

// exportBatch returns a recv call that yields relationship r<i> and cursor-<i>.
func exportBatch(i int) func() (*v1.ExportBulkRelationshipsResponse, error) {
	return func() (*v1.ExportBulkRelationshipsResponse, error) {
		return &v1.ExportBulkRelationshipsResponse{
			Relationships: []*v1.Relationship{{
				Resource: &v1.ObjectReference{ObjectType: "resource", ObjectId: fmt.Sprintf("r%d", i)},
				Relation: "view",
				Subject: &v1.SubjectReference{
					Object: &v1.ObjectReference{ObjectType: "user", ObjectId: "jim"},
				},
			}},
			AfterResultCursor: &v1.Cursor{Token: fmt.Sprintf("cursor-%d", i)},
		}, nil
	}
}

func TestBackupCreateImplResumesAfterStreamResets(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// More resets than the retry limit, each one after a batch arrived.
		resets := defaultMaxRetries + 2

		mockClient := &mockClientForBackup{
			t: t,
			schemaCalls: []func() (*v1.ReadSchemaResponse, error){
				func() (*v1.ReadSchemaResponse, error) {
					return &v1.ReadSchemaResponse{ReadAt: &v1.ZedToken{Token: "init"}}, nil
				},
			},
			exportCalls: []func(t *testing.T, req *v1.ExportBulkRelationshipsRequest){
				func(_ *testing.T, _ *v1.ExportBulkRelationshipsRequest) {},
			},
		}
		for i := range resets {
			mockClient.recvCalls = append(mockClient.recvCalls, exportBatch(i), streamReset)
			mockClient.exportCalls = append(mockClient.exportCalls, func(t *testing.T, req *v1.ExportBulkRelationshipsRequest) {
				require.NotNil(t, req.OptionalCursor, "cursor should be set on retry")
				require.Equal(t, fmt.Sprintf("cursor-%d", i), req.OptionalCursor.Token)
			})
		}
		mockClient.recvCalls = append(mockClient.recvCalls, exportBatch(resets))

		encoder := &backupformat.MockEncoder{}

		start := time.Now()
		err := backupCreateImpl(t.Context(), mockClient, encoder, "", 0)
		require.NoError(t, err)
		// A batch resets the backoff, so every wait is a short first one.
		require.Less(t, time.Since(start), time.Second)

		require.True(t, encoder.Complete, "expecting encoder to be marked complete")
		require.Len(t, encoder.Relationships, resets+1)
		for i, rel := range encoder.Relationships {
			require.Equal(t, fmt.Sprintf("r%d", i), rel.Resource.ObjectId)
		}

		mockClient.assertAllRecvCalls()
		require.Equal(t, len(mockClient.exportCalls), mockClient.exportCallsIndex)
	})
}

func TestBackupCreateImplGivesUpWithoutProgress(t *testing.T) {
	for _, tc := range []struct {
		name string
		// batches is how many batches arrive before every stream starts failing.
		batches int
	}{
		{name: "before the first batch", batches: 0},
		{name: "after a batch", batches: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				mockClient := &mockClientForBackup{
					t: t,
					schemaCalls: []func() (*v1.ReadSchemaResponse, error){
						func() (*v1.ReadSchemaResponse, error) {
							return &v1.ReadSchemaResponse{ReadAt: &v1.ZedToken{Token: "init"}}, nil
						},
					},
					exportCalls: []func(t *testing.T, req *v1.ExportBulkRelationshipsRequest){
						func(_ *testing.T, _ *v1.ExportBulkRelationshipsRequest) {},
					},
				}
				for i := range tc.batches {
					mockClient.recvCalls = append(mockClient.recvCalls, exportBatch(i))
				}
				// The initial stream fails, and so does every retry.
				mockClient.recvCalls = append(mockClient.recvCalls, streamReset)
				for range defaultMaxRetries {
					mockClient.recvCalls = append(mockClient.recvCalls, streamReset)
					mockClient.exportCalls = append(mockClient.exportCalls, func(t *testing.T, req *v1.ExportBulkRelationshipsRequest) {
						require.Equal(t, "init", req.Consistency.GetAtExactSnapshot().GetToken())
						if tc.batches == 0 {
							require.Nil(t, req.OptionalCursor, "no cursor exists before the first batch")
							return
						}
						require.Equal(t, fmt.Sprintf("cursor-%d", tc.batches-1), req.OptionalCursor.GetToken())
					})
				}

				encoder := &backupformat.MockEncoder{}

				start := time.Now()
				err := backupCreateImpl(t.Context(), mockClient, encoder, "", 0)
				require.ErrorContains(t, err, fmt.Sprintf("export made no progress after %d retries", defaultMaxRetries))
				require.Equal(t, codes.Internal, status.Code(err))
				// Without a batch in between, the waits grow from one retry to the next.
				require.Greater(t, time.Since(start), 2*time.Second)
				require.False(t, encoder.Complete)
				require.Len(t, encoder.Relationships, tc.batches)

				mockClient.assertAllRecvCalls()
				require.Equal(t, len(mockClient.exportCalls), mockClient.exportCallsIndex)
			})
		})
	}
}

func TestBackupCreateImplCanceledWhileWaitingToRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		mockClient := &mockClientForBackup{
			t: t,
			schemaCalls: []func() (*v1.ReadSchemaResponse, error){
				func() (*v1.ReadSchemaResponse, error) {
					return &v1.ReadSchemaResponse{ReadAt: &v1.ZedToken{Token: "init"}}, nil
				},
			},
			recvCalls: []func() (*v1.ExportBulkRelationshipsResponse, error){
				func() (*v1.ExportBulkRelationshipsResponse, error) {
					// Fires during the wait that follows this failure.
					time.AfterFunc(time.Millisecond, cancel)
					return nil, errStreamReset
				},
			},
			exportCalls: []func(t *testing.T, req *v1.ExportBulkRelationshipsRequest){
				func(_ *testing.T, _ *v1.ExportBulkRelationshipsRequest) {},
			},
		}

		start := time.Now()
		err := backupCreateImpl(ctx, mockClient, &backupformat.MockEncoder{}, "", 0)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, mockClient.exportCallsIndex, "no stream should be opened after cancellation")
		// The shortest possible first wait is half of defaultBackoff.
		require.Less(t, time.Since(start), defaultBackoff/2, "cancellation should end the wait early")
	})
}

func TestBackupCreateImplPermissionDenied(t *testing.T) {
	mockClient := &mockClientForBackup{
		t: t,
		schemaCalls: []func() (*v1.ReadSchemaResponse, error){
			func() (*v1.ReadSchemaResponse, error) {
				return nil, status.Error(codes.PermissionDenied, "permission denied")
			},
		},
	}

	encoder := &backupformat.MockEncoder{}

	err := backupCreateImpl(t.Context(), mockClient, encoder, "", 0)
	require.Error(t, err)
	require.Contains(t, err.Error(), "error reading schema")
	require.False(t, encoder.Complete, "encoder should not be marked complete on error")
}

func TestBackupCreateImplServerlessPath(t *testing.T) {
	mockClient := &mockClientForBackup{
		t: t,
		schemaCalls: []func() (*v1.ReadSchemaResponse, error){
			func() (*v1.ReadSchemaResponse, error) {
				// ReadAt == nil signals serverless
				return &v1.ReadSchemaResponse{
					SchemaText: "definition user {}",
					ReadAt:     nil,
				}, nil
			},
		},
		readRelCalls: []func() (*v1.ReadRelationshipsResponse, error){
			// revisionForServerless will try to read relationships to determine revision
			func() (*v1.ReadRelationshipsResponse, error) {
				return &v1.ReadRelationshipsResponse{
					ReadAt: &v1.ZedToken{Token: "serverless-rev"},
					Relationship: &v1.Relationship{
						Resource: &v1.ObjectReference{ObjectType: "user", ObjectId: "1"},
						Relation: "...",
						Subject: &v1.SubjectReference{
							Object: &v1.ObjectReference{ObjectType: "user", ObjectId: "1"},
						},
					},
					AfterResultCursor: &v1.Cursor{Token: "cursor-1"},
				}, nil
			},
			// Then the actual ReadRelationships for backup will read until EOF
			func() (*v1.ReadRelationshipsResponse, error) {
				return &v1.ReadRelationshipsResponse{
					ReadAt: &v1.ZedToken{Token: "serverless-rev"},
					Relationship: &v1.Relationship{
						Resource: &v1.ObjectReference{ObjectType: "user", ObjectId: "1"},
						Relation: "member",
						Subject: &v1.SubjectReference{
							Object: &v1.ObjectReference{ObjectType: "user", ObjectId: "2"},
						},
					},
					AfterResultCursor: &v1.Cursor{Token: "cursor-2"},
				}, nil
			},
		},
	}

	encoder := &backupformat.MockEncoder{}

	err := backupCreateImpl(t.Context(), mockClient, encoder, "", 0)
	require.NoError(t, err)
	require.True(t, encoder.Complete, "encoder should be marked complete")
	require.Len(t, encoder.Relationships, 1)
	require.Equal(t, "user", encoder.Relationships[0].Resource.ObjectType)
}

func TestBackupCreateImplResumeWithCursor(t *testing.T) {
	resumeCursor := "resume-token"
	mockClient := &mockClientForBackup{
		t: t,
		schemaCalls: []func() (*v1.ReadSchemaResponse, error){
			func() (*v1.ReadSchemaResponse, error) {
				return &v1.ReadSchemaResponse{
					ReadAt: &v1.ZedToken{Token: "init"},
				}, nil
			},
		},
		recvCalls: []func() (*v1.ExportBulkRelationshipsResponse, error){
			func() (*v1.ExportBulkRelationshipsResponse, error) {
				return &v1.ExportBulkRelationshipsResponse{
					Relationships: []*v1.Relationship{{
						Resource: &v1.ObjectReference{ObjectType: "resource", ObjectId: "resumed"},
						Relation: "view",
						Subject: &v1.SubjectReference{
							Object: &v1.ObjectReference{ObjectType: "user", ObjectId: "jim"},
						},
					}},
					AfterResultCursor: &v1.Cursor{Token: "final-cursor"}, //nolint:gosec
				}, nil
			},
		},
		exportCalls: []func(t *testing.T, req *v1.ExportBulkRelationshipsRequest){
			func(t *testing.T, req *v1.ExportBulkRelationshipsRequest) {
				require.NotNil(t, req.OptionalCursor, "cursor should be set for resume")
				require.Equal(t, resumeCursor, req.OptionalCursor.Token)
				require.Nil(t, req.Consistency, "consistency should not be set when resuming")
			},
		},
	}

	encoder := &backupformat.MockEncoder{}

	err := backupCreateImpl(t.Context(), mockClient, encoder, resumeCursor, 0)
	require.NoError(t, err)

	require.True(t, encoder.Complete)
	require.Len(t, encoder.Relationships, 1)
	require.Equal(t, "resumed", encoder.Relationships[0].Resource.ObjectId)
}

func TestRevisionForServerless(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// create a spicedb server
	srv := zedtesting.NewTestServer(ctx, t)
	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.Run(ctx)
	}()
	conn, err := srv.NewClient()
	require.NoError(t, err)

	c, err := zedtesting.ClientFromConn(conn)(nil)
	require.NoError(t, err)

	// write a schema
	schemaText := `definition user {}
definition document {
   relation view: user 
}`
	schema, err := compiler.Compile(
		compiler.InputSchema{Source: "schema", SchemaString: schemaText},
		compiler.AllowUnprefixedObjectType(),
		compiler.SkipValidation(),
	)
	require.NoError(t, err)
	_, err = c.WriteSchema(ctx, &v1.WriteSchemaRequest{Schema: schemaText})
	require.NoError(t, err)

	// query for serverless revision when there are no relationships in the system should return error
	res, err := revisionForServerless(ctx, c, schema)
	require.ErrorContains(t, err, "no relationships found")
	require.Nil(t, res)

	// write relationships for the *second* object definition
	_, err = c.WriteRelationships(ctx, &v1.WriteRelationshipsRequest{
		Updates: []*v1.RelationshipUpdate{
			{
				Operation: v1.RelationshipUpdate_OPERATION_CREATE,
				Relationship: &v1.Relationship{
					Resource: &v1.ObjectReference{ObjectType: "document", ObjectId: "1"},
					Relation: "view",
					Subject: &v1.SubjectReference{
						Object: &v1.ObjectReference{ObjectType: "user", ObjectId: "maria"},
					},
				},
			},
		},
	})
	require.NoError(t, err)

	// now, we should have a result
	res, err = revisionForServerless(ctx, c, schema)
	require.NoError(t, err)
	require.NotNil(t, res)

	cancel()
	require.NoError(t, <-errCh)
}

type mockClientForBackup struct {
	client.Client
	t                *testing.T
	schemaCalls      []func() (*v1.ReadSchemaResponse, error)
	schemaCallsIndex int
	recvCalls        []func() (*v1.ExportBulkRelationshipsResponse, error)
	recvCallIndex    int
	// exportCalls provides a handle on the calls made to ExportBulkRelationships,
	// allowing for assertions to be made against those calls.
	exportCalls      []func(t *testing.T, req *v1.ExportBulkRelationshipsRequest)
	exportCallsIndex int
	// readRelCalls are used for the serverless path (ReadRelationships)
	readRelCalls     []func() (*v1.ReadRelationshipsResponse, error)
	readRelCallIndex int
}

// mockExportStream implements grpc.ServerStreamingClient for ExportBulkRelationships
type mockExportStream struct {
	grpc.ServerStreamingClient[v1.ExportBulkRelationshipsResponse]
	mock *mockClientForBackup
	// failed is set once Recv returns an error; a stream can't be read after that.
	failed bool
}

func (s *mockExportStream) Recv() (*v1.ExportBulkRelationshipsResponse, error) {
	require.False(s.mock.t, s.failed, "Recv called on a stream that already failed")
	// If we've run through all our calls, return an EOF
	if s.mock.recvCallIndex == len(s.mock.recvCalls) {
		return nil, io.EOF
	}
	recvCall := s.mock.recvCalls[s.mock.recvCallIndex]
	s.mock.recvCallIndex++
	resp, err := recvCall()
	s.failed = err != nil
	return resp, err
}

// mockReadRelStream implements grpc.ServerStreamingClient for ReadRelationships
type mockReadRelStream struct {
	grpc.ServerStreamingClient[v1.ReadRelationshipsResponse]
	mock *mockClientForBackup
}

func (s *mockReadRelStream) Recv() (*v1.ReadRelationshipsResponse, error) {
	if s.mock.readRelCallIndex == len(s.mock.readRelCalls) {
		return nil, io.EOF
	}
	call := s.mock.readRelCalls[s.mock.readRelCallIndex]
	s.mock.readRelCallIndex++
	return call()
}

func (m *mockClientForBackup) ReadSchema(_ context.Context, _ *v1.ReadSchemaRequest, _ ...grpc.CallOption) (*v1.ReadSchemaResponse, error) {
	if m.schemaCalls == nil || m.schemaCallsIndex == len(m.schemaCalls) {
		m.t.FailNow()
		return nil, nil
	}

	schemaCall := m.schemaCalls[m.schemaCallsIndex]
	m.schemaCallsIndex++
	return schemaCall()
}

func (m *mockClientForBackup) ExportBulkRelationships(_ context.Context, req *v1.ExportBulkRelationshipsRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[v1.ExportBulkRelationshipsResponse], error) {
	if m.exportCalls == nil {
		return &mockExportStream{mock: m}, nil
	} else if m.exportCallsIndex == len(m.exportCalls) {
		m.t.FailNow()
		return &mockExportStream{mock: m}, nil
	}
	exportCall := m.exportCalls[m.exportCallsIndex]
	m.exportCallsIndex++
	exportCall(m.t, req)
	return &mockExportStream{mock: m}, nil
}

func (m *mockClientForBackup) ReadRelationships(_ context.Context, _ *v1.ReadRelationshipsRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[v1.ReadRelationshipsResponse], error) {
	return &mockReadRelStream{mock: m}, nil
}

// assertAllRecvCalls asserts that the number of invocations is as expected
func (m *mockClientForBackup) assertAllRecvCalls() {
	require.Equal(m.t, len(m.recvCalls), m.recvCallIndex, "the number of provided recvCalls should match the number of invocations")
}
