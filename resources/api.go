package resources

import (
	"bytes"
	"context"
	"fmt"
	"os"

	"github.com/yoheimuta/go-protoparser/v4"
	"github.com/yoheimuta/go-protoparser/v4/parser"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/shared"
	"github.com/codefly-dev/core/standards"
	"github.com/codefly-dev/core/wool"
	openapiloads "github.com/go-openapi/loads"
	openapispec "github.com/go-openapi/spec"
)

func NewAPI(_ context.Context, endpoint *Endpoint, api *basev1.API) (*basev1.Endpoint, error) {
	if endpoint == nil {
		return nil, fmt.Errorf("endpoint is nil")
	}
	kind := APIString(api)
	health, err := endpoint.Health.Proto(kind)
	if err != nil {
		return nil, fmt.Errorf("endpoint %q health: %w", endpoint.Name, err)
	}
	return &basev1.Endpoint{
		Module:     endpoint.Module,
		Service:    endpoint.Service,
		Name:       endpoint.Name,
		Api:        kind,
		ApiDetails: api,
		Health:     health,
		// All THREE axes, because an endpoint is not described by reach alone:
		// visibility is who may call, exposure is whether an address reachable
		// from outside the workspace is asked for, and location is where the
		// endpoint lives. Carrying only visibility produced a public endpoint
		// with no exposure — a declaration this package's own validator
		// refuses — so an agent that materialized its endpoint here emitted
		// one it could not then load, and the refusal named the module's
		// manifest rather than this conversion. Light() already carries all
		// three; this did not.
		Visibility: endpoint.Visibility,
		Exposure:   endpoint.Exposure,
		Location:   endpoint.Location,
	}, nil
}

func APIString(api *basev1.API) string {
	if api == nil {
		return standards.Unknown
	}
	if api.Value == nil {
		return standards.Unknown
	}
	switch api.Value.(type) {
	case *basev1.API_Grpc:
		return standards.GRPC
	case *basev1.API_Rest:
		return standards.REST
	case *basev1.API_Http:
		return standards.HTTP
	case *basev1.API_Tcp:
		return standards.TCP
	}
	return standards.Unknown
}

func ToGrpcAPI(grpc *basev1.GrpcAPI) *basev1.API {
	return &basev1.API{
		Value: &basev1.API_Grpc{
			Grpc: grpc,
		},
	}
}

func LoadGrpcAPI(_ context.Context, f *string) (*basev1.GrpcAPI, error) {
	if f == nil {
		return &basev1.GrpcAPI{}, nil
	}
	filename := *f
	// Read the file content
	content, err := os.ReadFile(filename)
	if err != nil {
		return nil, fmt.Errorf("failed to read file %s: %v", filename, err)
	}

	got, err := protoparser.Parse(bytes.NewReader(content))
	if err != nil {
		return nil, fmt.Errorf("failed to parse proto file %s: %v", filename, err)
	}

	var rpcs []*basev1.RPC
	var packageName string
	for _, element := range got.ProtoBody {
		switch element := element.(type) {
		case *parser.Package:
			packageName = element.Name
		case *parser.Service:
			for _, inside := range element.ServiceBody {
				if rpc, ok := inside.(*parser.RPC); ok {
					rpcs = append(rpcs, &basev1.RPC{Name: rpc.RPCName, ServiceName: element.ServiceName})
				}
			}
		}
	}
	return &basev1.GrpcAPI{Proto: content, Package: packageName, Rpcs: rpcs}, nil
}

func ToRestAPI(rest *basev1.RestAPI) *basev1.API {
	return &basev1.API{
		Value: &basev1.API_Rest{
			Rest: rest,
		},
	}
}

func LoadRestAPI(ctx context.Context, f *string) (*basev1.RestAPI, error) {
	w := wool.Get(ctx).In("endpoints.NewRestAPIFromOpenAPI")
	if f == nil {
		return &basev1.RestAPI{}, nil
	}
	filename := *f
	w.Debug("loading REST GetAPI from file", wool.FileField(filename))
	exists, err := shared.FileExists(ctx, filename)
	if err != nil {
		return nil, w.Wrapf(err, "failed to check file existence")
	}
	if !exists {
		return nil, w.NewError("file does not exist")
	}
	// Read the file content
	content, err := os.ReadFile(filename)
	if err != nil {
		return nil, w.Wrapf(err, "failed to read file")
	}
	openapi, err := ParseOpenAPI(content)
	if err != nil {
		return nil, w.Wrapf(err, "failed to parse openapi spec")
	}

	if openapi == nil || openapi.Paths == nil {
		return nil, w.NewError("OpenAPI paths must be an object")
	}
	groupMap := make(map[string]*basev1.RestRouteGroup)
	for path := range openapi.Paths.Paths {
		var group *basev1.RestRouteGroup
		var ok bool
		if group, ok = groupMap[path]; !ok {
			// Set Path: GroupKey() keys on group.Path, so leaving it empty
			// collapsed every group of an endpoint into one mis-named group.
			group = &basev1.RestRouteGroup{Path: path}
			groupMap[path] = group
		}
		item := openapi.Paths.Paths[path]
		methods := getHTTPMethodsFromPathItem(&item)
		for _, method := range methods {
			route := &basev1.RestRoute{Path: path, Method: method}
			group.Routes = append(group.Routes, route)
		}
	}
	var groups []*basev1.RestRouteGroup
	for _, group := range groupMap {
		groups = append(groups, group)
	}
	return &basev1.RestAPI{Openapi: content, Groups: groups}, nil
}

func EndpointRestAPI(endpoint *basev1.Endpoint) *basev1.RestAPI {
	if endpoint == nil {
		return nil
	}
	if endpoint.ApiDetails == nil {
		return nil
	}
	switch v := endpoint.ApiDetails.Value.(type) {
	case *basev1.API_Rest:
		return v.Rest
	default:
		return nil
	}
}

type HTTPAPI struct{}

func (h *HTTPAPI) Proto() (*basev1.API, error) {
	return &basev1.API{
		Value: &basev1.API_Http{
			Http: &basev1.HttpAPI{}},
	}, nil
}

func LoadHTTPAPI(_ context.Context) (*basev1.HttpAPI, error) {
	return &basev1.HttpAPI{}, nil
}

func ToHTTPAPI(http *basev1.HttpAPI) *basev1.API {
	return &basev1.API{
		Value: &basev1.API_Http{
			Http: http,
		},
	}
}

type TCP struct{}

func NewTCP() (*TCP, error) {
	return &TCP{}, nil
}

func (*TCP) Proto() (*basev1.API, error) {
	// Add a GrpcAPI message with the file content
	tcp := &basev1.TcpAPI{}
	// Add an GetAPI message with the GrpcAPI message
	api := &basev1.API{
		Value: &basev1.API_Tcp{
			Tcp: tcp,
		},
	}
	return api, nil
}

func LoadTCPAPI(_ context.Context) (*basev1.TcpAPI, error) {
	return &basev1.TcpAPI{}, nil
}

func ToTCPAPI(tcp *basev1.TcpAPI) *basev1.API {
	return &basev1.API{
		Value: &basev1.API_Tcp{
			Tcp: tcp,
		},
	}
}

/* Helpers */

func ParseOpenAPI(spec []byte) (*openapispec.Swagger, error) {
	if err := checkOpenAPIPaths(spec); err != nil {
		return nil, err
	}
	analyzed, err := openapiloads.Analyzed(spec, "2.0")
	if err != nil {
		return nil, err
	}
	return analyzed.Spec(), nil
}

func getHTTPMethodsFromPathItem(pathItem *openapispec.PathItem) []basev1.HTTPMethod {
	var methods []basev1.HTTPMethod

	if pathItem.Get != nil {
		methods = append(methods, basev1.HTTPMethod_GET)
	}
	if pathItem.Post != nil {
		methods = append(methods, basev1.HTTPMethod_POST)
	}
	if pathItem.Put != nil {
		methods = append(methods, basev1.HTTPMethod_PUT)
	}
	if pathItem.Delete != nil {
		methods = append(methods, basev1.HTTPMethod_DELETE)
	}
	if pathItem.Options != nil {
		methods = append(methods, basev1.HTTPMethod_OPTIONS)
	}
	if pathItem.Head != nil {
		methods = append(methods, basev1.HTTPMethod_HEAD)
	}
	if pathItem.Patch != nil {
		methods = append(methods, basev1.HTTPMethod_PATCH)
	}
	return methods
}

func LightAPI(api *basev1.API) *basev1.API {
	switch v := api.Value.(type) {
	case *basev1.API_Grpc:
		return &basev1.API{
			Value: &basev1.API_Grpc{},
		}
	case *basev1.API_Rest:
		return &basev1.API{
			Value: &basev1.API_Rest{
				Rest: &basev1.RestAPI{Groups: v.Rest.Groups},
			},
		}
	case *basev1.API_Http:
		return &basev1.API{
			Value: &basev1.API_Http{},
		}
	case *basev1.API_Tcp:
		return &basev1.API{
			Value: &basev1.API_Tcp{},
		}
	default:
		return nil
	}
}

func RestRoutes(rest *basev1.RestAPI) string {
	if rest == nil {
		return ""
	}
	// display only all the rest groups
	return fmt.Sprintf("%v", rest.Groups)
}
