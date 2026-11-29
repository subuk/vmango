package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"subuk/vmango/auth"
	"subuk/vmango/compute"
	"subuk/vmango/config"
	"subuk/vmango/libvirt/hardware"
	"subuk/vmango/tasks"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/gorilla/mux"
	"github.com/rs/zerolog"
	"golang.org/x/oauth2"
)

var AppVersion string

type Environ struct {
	backends           compute.CloudRegistry
	hardwareProfiles   map[string]map[string]hardware.Profile
	imageProfiles      map[string]map[string]string
	namespaces         *compute.NamespaceService
	workloads          *compute.WorkloadService
	administration     *compute.AdministrationService
	clouds             *compute.LibvirtCloudService
	cloudInitTemplates *compute.CloudInitTemplateService
	logger             zerolog.Logger
	router             *mux.Router
	networks           *compute.NetworkService
	keys               *compute.KeyService
	volpools           *compute.VolumePoolService
	nodes              *compute.NodeService
	volumes            *compute.VolumeService
	vms                *compute.VirtualMachineService
	images             *compute.ImageService
	vmanager           *compute.VirtualMachineManager
	cfg                *config.APIConfig
	auth               *auth.Service
	tasks              *tasks.Service
	oauth2             *oauth2.Config
	oidcp              *oidc.Provider
}

// Services contains optional application services supplied by bootstrap.
type Services struct {
	Workloads          *compute.WorkloadService
	Namespaces         *compute.NamespaceService
	Administration     *compute.AdministrationService
	CloudInitTemplates *compute.CloudInitTemplateService
}

func New(cfg *config.Config, logger zerolog.Logger,
	networks *compute.NetworkService, keys *compute.KeyService,
	volpools *compute.VolumePoolService, nodes *compute.NodeService,
	volumes *compute.VolumeService, vms *compute.VirtualMachineService,
	vmanager *compute.VirtualMachineManager, images *compute.ImageService,
	authentication *auth.Service,
	taskService *tasks.Service,
	services ...Services,
) (http.Handler, error) {
	if cfg.API.APIDisabled {
		return nil, fmt.Errorf("the frontend requires the API; remove api_disabled after reviewing the migration guide")
	}
	if authentication == nil {
		return nil, fmt.Errorf("authentication service is required")
	}
	if taskService == nil {
		return nil, fmt.Errorf("durable task service is required")
	}
	if err := auth.ValidateKey(cfg.API.JWTSigningKey); err != nil {
		return nil, fmt.Errorf("jwt_signing_key: %w", err)
	}

	env := &Environ{cfg: &cfg.API, logger: logger, router: mux.NewRouter(), networks: networks, keys: keys, volpools: volpools, nodes: nodes, volumes: volumes, vms: vms, vmanager: vmanager, images: images, auth: authentication, tasks: taskService}
	profiles, err := cfg.HardwareProfiles()
	env.hardwareProfiles = profiles
	if err != nil {
		return nil, err
	}
	env.imageProfiles = map[string]map[string]string{}
	for _, cloud := range cfg.Clouds {
		env.imageProfiles[cloud.ID] = map[string]string{}
		for _, image := range cloud.Images {
			env.imageProfiles[cloud.ID][image.ID] = image.HardwareProfile
		}
	}
	if vmanager != nil {
		env.clouds = vmanager.Clouds
		if env.clouds != nil {
			env.backends = env.clouds.Registry(nil)
		}
	}
	if len(services) > 0 {
		env.workloads = services[0].Workloads
		if env.workloads != nil && env.workloads.Backends != nil {
			env.backends = env.workloads.Backends
		}
		env.namespaces = services[0].Namespaces
		env.administration = services[0].Administration
		env.cloudInitTemplates = services[0].CloudInitTemplates
	}
	if env.namespaces == nil {
		definitions, err := cfg.NamespaceDefinitions()
		if err != nil {
			return nil, err
		}
		env.namespaces, err = compute.NewNamespaceService(definitions)
		if err != nil {
			return nil, err
		}
	}
	if env.administration == nil {
		snapshot, err := cfg.AdministrationSnapshot(AppVersion)
		if err != nil {
			return nil, fmt.Errorf("build accepted administration snapshot: %w", err)
		}
		env.administration = compute.NewAdministrationService(snapshot, nil)
	}
	env.administration = env.administration.WithNamespaces(env.namespaces)
	if cfg.API.Oidc.ClientId != "" {
		provider, err := oidc.NewProvider(context.Background(), cfg.API.Oidc.IssuerUrl)
		if err != nil {
			return nil, fmt.Errorf("initialize OIDC provider: %w", err)
		}
		env.oidcp = provider
		env.oauth2 = &oauth2.Config{ClientID: cfg.API.Oidc.ClientId, ClientSecret: cfg.API.Oidc.ClientSecret, RedirectURL: strings.TrimRight(cfg.API.BaseUrl, "/") + "/login-oidc-callback/", Scopes: cfg.API.Oidc.Scopes, Endpoint: provider.Endpoint()}
	}
	env.registerAPI()
	env.router.Handle("/login-oidc/", env.apiGuard(http.HandlerFunc(env.OidcLoginRedirect), false)).Methods("GET")
	// A provider returns through a cross-site GET; state and PKCE authenticate it.
	env.router.HandleFunc("/login-oidc-callback/", env.OidcLoginCallback).Methods("GET")
	env.registerUI()
	return protectCrossOrigin(env, &cfg.API), nil
}

func (e *Environ) ServeHTTP(w http.ResponseWriter, r *http.Request) { e.router.ServeHTTP(w, r) }
