package commands

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/authzed/authzed-go/pkg/requestmeta"
	v1 "github.com/authzed/authzed-go/proto/authzed/api/v1"
	"github.com/authzed/spicedb/pkg/genutil/slicez"
	"github.com/authzed/spicedb/pkg/spiceerrors"
	"github.com/authzed/spicedb/pkg/tuple"

	"github.com/authzed/zed/internal/client"
	"github.com/authzed/zed/internal/console"
	"github.com/authzed/zed/internal/zedtesting"
)

func init() {
	zerolog.SetGlobalLevel(zerolog.Disabled)
}

type mockCheckClient struct {
	v1.SchemaServiceClient
	v1.PermissionsServiceClient
	v1.WatchServiceClient
	v1.ExperimentalServiceClient

	t              *testing.T
	validProtoText bool
}

func (m *mockCheckClient) CheckPermission(_ context.Context, _ *v1.CheckPermissionRequest, _ ...grpc.CallOption) (*v1.CheckPermissionResponse, error) {
	debugInfo := &v1.DebugInformation{}
	protoText := debugInfo.String()
	if !m.validProtoText {
		protoText = "invalid"
	}

	err := spiceerrors.WithCodeAndDetailsAsError(errors.New("test"), codes.FailedPrecondition, &errdetails.ErrorInfo{
		Reason: v1.ErrorReason_name[int32(v1.ErrorReason_ERROR_REASON_MAXIMUM_DEPTH_EXCEEDED)],
		Domain: "test",
		Metadata: map[string]string{
			"debug_trace_proto_text": protoText,
		},
	})
	return &v1.CheckPermissionResponse{}, err
}

func TestCheckErrorWithDebugInformation(t *testing.T) {
	mock := func(*cobra.Command) (client.Client, error) {
		return &mockCheckClient{t: t, validProtoText: true}, nil
	}

	originalClient := client.NewClient
	client.NewClient = mock
	defer func() {
		client.NewClient = originalClient
	}()

	cmd := &cobra.Command{}
	cmd.Flags().Bool("explain", false, "requests debug information from SpiceDB and prints out a trace of the requests")
	cmd.Flags().Bool("schema", false, "requests debug information from SpiceDB and prints out the schema used")
	cmd.Flags().Bool("error-on-no-permission", false, "if true, zed will return exit code 1 if subject does not have unconditional permission")
	cmd.Flags().String("caveat-context", "", "the caveat context to send along with the check, in JSON form")
	registerConsistencyFlags(cmd.Flags())
	registerDispatchStrategyFlag(cmd.Flags())

	err := checkCmdFunc(cmd, []string{"object:1", "perm", "object:2"})
	require.Error(t, err)
	require.ErrorContains(t, err, "test")
}

func TestCheckErrorWithInvalidDebugInformation(t *testing.T) {
	mock := func(*cobra.Command) (client.Client, error) {
		return &mockCheckClient{t: t, validProtoText: false}, nil
	}

	originalClient := client.NewClient
	client.NewClient = mock
	defer func() {
		client.NewClient = originalClient
	}()

	cmd := &cobra.Command{}
	cmd.Flags().Bool("explain", false, "requests debug information from SpiceDB and prints out a trace of the requests")
	cmd.Flags().Bool("schema", false, "requests debug information from SpiceDB and prints out the schema used")
	cmd.Flags().Bool("error-on-no-permission", false, "if true, zed will return exit code 1 if subject does not have unconditional permission")
	cmd.Flags().String("caveat-context", "", "the caveat context to send along with the check, in JSON form")
	registerConsistencyFlags(cmd.Flags())
	registerDispatchStrategyFlag(cmd.Flags())

	err := checkCmdFunc(cmd, []string{"object:1", "perm", "object:2"})
	require.Error(t, err)
	require.ErrorContains(t, err, "unknown field: invalid")
}

func TestLookupResourcesCommand(t *testing.T) {
	ctx := t.Context()
	srv := zedtesting.NewTestServer(ctx, t)
	go func() {
		assert.NoError(t, srv.Run(ctx))
	}()
	conn, err := srv.NewClient()
	require.NoError(t, err)

	originalClient := client.NewClient
	defer func() {
		client.NewClient = originalClient
	}()

	client.NewClient = zedtesting.ClientFromConn(conn)

	c, err := zedtesting.ClientFromConn(conn)(nil)
	require.NoError(t, err)

	_, err = c.WriteSchema(ctx, &v1.WriteSchemaRequest{Schema: testSchema})
	require.NoError(t, err)

	var updates []*v1.RelationshipUpdate
	for i := 0; i < 10; i++ {
		updates = append(updates, &v1.RelationshipUpdate{
			Operation:    v1.RelationshipUpdate_OPERATION_TOUCH,
			Relationship: tuple.MustParseV1Rel(fmt.Sprintf("test/resource:%d#reader@test/user:1", i)),
		})
	}

	_, err = c.WriteRelationships(ctx, &v1.WriteRelationshipsRequest{Updates: updates})
	require.NoError(t, err)

	// we override this to obtain the results being printed and validate them
	previous := console.Println
	defer func() {
		console.Println = previous
	}()
	var count int
	console.Println = func(values ...any) {
		count += len(values)
	}

	// use test callback to make sure pagination is correct
	var receivedPageSizes []uint
	newLookupResourcesPageCallbackForTests = func(readPageSize uint) {
		receivedPageSizes = append(receivedPageSizes, readPageSize)
	}
	defer func() {
		newLookupResourcesPageCallbackForTests = nil
	}()

	// test no page size, server computes returns all resources in one go
	cmd := testLookupResourcesCommand(t, 0, 0, false)
	err = lookupResourcesCmdFunc(cmd, []string{"test/resource", "read", "test/user:1"})
	require.NoError(t, err)
	require.Equal(t, 10, count)
	require.Equal(t, []uint{10}, receivedPageSizes)

	// use page size same as number of elements
	count = 0
	receivedPageSizes = nil
	cmd = testLookupResourcesCommand(t, 10, 0, false)
	err = lookupResourcesCmdFunc(cmd, []string{"test/resource", "read", "test/user:1"})
	require.NoError(t, err)
	require.Equal(t, 10, count)
	require.Equal(t, []uint{10, 0}, receivedPageSizes)

	// use odd page size
	count = 0
	receivedPageSizes = nil
	cmd = testLookupResourcesCommand(t, 3, 0, false)
	err = lookupResourcesCmdFunc(cmd, []string{"test/resource", "read", "test/user:1"})
	require.NoError(t, err)
	require.Equal(t, 10, count)
	require.Equal(t, []uint{3, 3, 3, 1}, receivedPageSizes)

	// Request batching against a server that does not support it (this test
	// server is an older SpiceDB that ignores optional_response_batch_size and
	// replies with the singular one-resource-per-message shape). zed must fall
	// back to reading the singular field and still return every resource.
	count = 0
	receivedPageSizes = nil
	cmd = testLookupResourcesCommand(t, 0, 5, false)
	err = lookupResourcesCmdFunc(cmd, []string{"test/resource", "read", "test/user:1"})
	require.NoError(t, err)
	require.Equal(t, 10, count, "singular fallback must return every resource when batching is unsupported")
}

func TestLookupResourcesMaxRecursionDebug(t *testing.T) {
	ctx := t.Context()
	srv := zedtesting.NewTestServer(ctx, t)
	go func() {
		assert.NoError(t, srv.Run(ctx))
	}()
	conn, err := srv.NewClient()
	require.NoError(t, err)

	originalClient := client.NewClient
	defer func() {
		client.NewClient = originalClient
	}()

	client.NewClient = zedtesting.ClientFromConn(conn)

	c, err := zedtesting.ClientFromConn(conn)(nil)
	require.NoError(t, err)

	circularSchema := `
	definition user {}

	definition folder {
		relation viewer: user
		relation parent: folder
		permission view = parent->view + viewer
	}

	definition resource {
		relation folder: folder
		permission view = folder->view
	}
	`
	_, err = c.WriteSchema(ctx, &v1.WriteSchemaRequest{Schema: circularSchema})
	require.NoError(t, err)

	relationships := []*v1.Relationship{
		tuple.MustParseV1Rel("folder:a#parent@folder:b"),
		tuple.MustParseV1Rel("folder:b#parent@folder:a"),
		tuple.MustParseV1Rel("folder:a#viewer@user:someuser"),
	}

	updates := slicez.Map(relationships, func(relationship *v1.Relationship) *v1.RelationshipUpdate {
		return &v1.RelationshipUpdate{
			Operation:    v1.RelationshipUpdate_OPERATION_TOUCH,
			Relationship: relationship,
		}
	})

	_, err = c.WriteRelationships(ctx, &v1.WriteRelationshipsRequest{Updates: updates})
	require.NoError(t, err)

	var output strings.Builder
	// we override this to obtain the results being printed and validate them
	previous := console.Error
	defer func() {
		console.Error = previous
	}()
	console.Error = func(format string) {
		output.WriteString(format)
	}

	// test no page size, server computes returns all resources in one go
	cmd := testLookupResourcesCommand(t, 0, 0, true)
	err = lookupResourcesCmdFunc(cmd, []string{"resource", "view", "user:someuser"})

	outputString := output.String()

	// Expecting a max depth error
	require.ErrorContains(t, err, "max depth exceeded")
	// Expecting certain output
	require.Contains(t, outputString, "- folder:a#view", "should contain reference to cycle member")
}

func testLookupResourcesCommand(t *testing.T, limit uint32, batchSize uint32, debug bool) *cobra.Command {
	return zedtesting.CreateTestCobraCommandWithFlagValue(t,
		zedtesting.BoolFlag{FlagName: "consistency-full", FlagValue: true},
		zedtesting.StringFlag{FlagName: "consistency-at-least"},
		zedtesting.BoolFlag{FlagName: "consistency-min-latency", FlagValue: false},
		zedtesting.StringFlag{FlagName: "consistency-at-exactly"},
		zedtesting.StringFlag{FlagName: "revision"},
		zedtesting.StringFlag{FlagName: "caveat-context"},
		zedtesting.UintFlag32{FlagName: "page-limit", FlagValue: limit},
		zedtesting.UintFlag32{FlagName: "response-batch-size", FlagValue: batchSize},
		zedtesting.BoolFlag{FlagName: "json"},
		zedtesting.StringFlag{FlagName: "cursor"},
		zedtesting.BoolFlag{FlagName: "show-cursor", FlagValue: false},
		zedtesting.BoolFlag{FlagName: "debug", FlagValue: debug},
		zedtesting.StringFlag{FlagName: "dispatch-strategy"})
}

// errRecorded fails the requests of recordingClient once it records them.
var errRecorded = status.Error(codes.Aborted, "recorded")

// recordingClient records the outgoing metadata of the permission requests it receives, and
// fails them with errRecorded.
type recordingClient struct {
	v1.SchemaServiceClient
	v1.PermissionsServiceClient
	v1.WatchServiceClient
	v1.ExperimentalServiceClient

	outgoing metadata.MD
}

func (m *recordingClient) record(ctx context.Context) error {
	m.outgoing, _ = metadata.FromOutgoingContext(ctx)
	return errRecorded
}

func (m *recordingClient) CheckPermission(ctx context.Context, _ *v1.CheckPermissionRequest, _ ...grpc.CallOption) (*v1.CheckPermissionResponse, error) {
	return nil, m.record(ctx)
}

func (m *recordingClient) CheckBulkPermissions(ctx context.Context, _ *v1.CheckBulkPermissionsRequest, _ ...grpc.CallOption) (*v1.CheckBulkPermissionsResponse, error) {
	return nil, m.record(ctx)
}

func (m *recordingClient) LookupResources(ctx context.Context, _ *v1.LookupResourcesRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[v1.LookupResourcesResponse], error) {
	return nil, m.record(ctx)
}

func (m *recordingClient) LookupSubjects(ctx context.Context, _ *v1.LookupSubjectsRequest, _ ...grpc.CallOption) (grpc.ServerStreamingClient[v1.LookupSubjectsResponse], error) {
	return nil, m.record(ctx)
}

func TestDispatchStrategyFlag(t *testing.T) {
	const override = "prefer_secondary(['tiger'], duration('50ms'))"

	// The commands are built as zed builds them, so the flag must be registered on each one.
	for _, command := range []struct {
		name string
		args []string
	}{
		{name: "check", args: []string{"document:1", "view", "user:1"}},
		{name: "bulk", args: []string{"document:1#view@user:1"}},
		{name: "lookup-resources", args: []string{"document", "view", "user:1"}},
		{name: "lookup-subjects", args: []string{"document:1", "view", "user"}},
	} {
		for _, tc := range []struct {
			name     string
			flag     string
			expected []string
		}{
			{name: "unset", flag: "", expected: nil},
			{name: "set", flag: override, expected: []string{override}},
		} {
			t.Run(command.name+"/"+tc.name, func(t *testing.T) {
				recording := &recordingClient{}
				originalClient := client.NewClient
				client.NewClient = func(*cobra.Command) (client.Client, error) { return recording, nil }
				defer func() {
					client.NewClient = originalClient
				}()

				root := &cobra.Command{Use: "zed"}
				RegisterPermissionCmd(root)
				cmd, _, err := root.Find([]string{"permission", command.name})
				require.NoError(t, err)
				require.NoError(t, cmd.Flags().Set("dispatch-strategy", tc.flag))
				cmd.SetContext(t.Context())

				require.ErrorContains(t, cmd.RunE(cmd, command.args), "recorded")
				require.Equal(t, tc.expected, recording.outgoing.Get(string(requestmeta.RequestDispatchStrategyKey)))
			})
		}
	}
}
