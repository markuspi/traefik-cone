package traefik_cone

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/traefik/genconf/dynamic"
)

// Config the plugin configuration.
type Config struct {
	// Expiration is the duration after which an allowlist IP expires.
	Expiration string `json:"expiration,omitempty"`
	// PersistenceFilepath is the optional path where the allowlist is persisted.
	PersistenceFilepath string `json:"persistenceFilepath,omitempty"`
	// Tokens are the accepted unlock tokens.
	Tokens []Token `json:"tokens,omitempty"`
}

// Token grants access to a set of groups.
type Token struct {
	Token string `json:"token,omitempty"`
	// TokenEnv is the name of an environment variable holding the token, as an alternative to Token.
	TokenEnv string   `json:"tokenEnv,omitempty"`
	Groups   []string `json:"groups,omitempty"`
}

// minTokenLength rejects tokens that are easy to guess.
const minTokenLength = 16

// CreateConfig creates the default plugin configuration.
func CreateConfig() *Config {
	return &Config{
		Expiration: "24h",
	}
}

// Provider a simple provider plugin.
type Provider struct {
	cancel     func()
	server     *http.Server
	serverAddr string
	// Map from ip to group to expiration time.
	allowList           map[string]map[string]time.Time
	allowListChan       chan unlockRequest
	tokens              []Token
	groups              []string
	expiration          time.Duration
	persistenceFilepath string
}

// AllowListEntry defines a serializable entry for persisted allowlist items.
type AllowListEntry struct {
	IP     string               `json:"ip"`
	Groups map[string]time.Time `json:"groups,omitempty"`
}

type unlockRequest struct {
	ip     string
	groups []string
}

// New creates a new Provider plugin.
func New(ctx context.Context, config *Config, name string) (*Provider, error) {
	expiration, err := time.ParseDuration(config.Expiration)
	if err != nil {
		return nil, err
	}

	tokens, err := resolveTokens(config.Tokens)
	if err != nil {
		return nil, err
	}

	groups, err := collectGroups(tokens)
	if err != nil {
		return nil, err
	}

	provider := &Provider{
		serverAddr:          "",
		allowList:           map[string]map[string]time.Time{},
		allowListChan:       make(chan unlockRequest, 10),
		tokens:              tokens,
		groups:              groups,
		expiration:          expiration,
		persistenceFilepath: config.PersistenceFilepath,
	}

	if provider.persistenceFilepath != "" {
		if err := provider.loadAllowList(); err != nil {
			return nil, err
		}
	}

	return provider, nil
}

// resolveTokens returns the tokens with values read from the environment filled in.
func resolveTokens(tokens []Token) ([]Token, error) {
	res := make([]Token, 0, len(tokens))
	for i, t := range tokens {
		if t.TokenEnv != "" {
			if t.Token != "" {
				return nil, fmt.Errorf("token %d must not set both token and tokenEnv", i+1)
			}
			t.Token = os.Getenv(t.TokenEnv)
			if t.Token == "" {
				return nil, fmt.Errorf("token %d: environment variable %s is not set or empty", i+1, t.TokenEnv)
			}
		}
		res = append(res, t)
	}
	return res, nil
}

// collectGroups validates the tokens and returns all groups they mention.
func collectGroups(tokens []Token) ([]string, error) {
	if len(tokens) == 0 {
		return nil, errors.New("at least one token is required")
	}

	valid := regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
	seen := map[string]bool{}
	var groups []string
	for i, t := range tokens {
		if len(t.Token) < minTokenLength {
			return nil, fmt.Errorf("token %d must be at least %d characters long", i+1, minTokenLength)
		}
		if len(t.Groups) == 0 {
			return nil, fmt.Errorf("token %d has no groups", i+1)
		}
		for _, g := range t.Groups {
			if !valid.MatchString(g) {
				return nil, fmt.Errorf("invalid group name %q", g)
			}
			if !seen[g] {
				seen[g] = true
				groups = append(groups, g)
			}
		}
	}
	sort.Strings(groups)
	return groups, nil
}

// groupsForToken returns the groups of the token, or nil if it is unknown.
func (p *Provider) groupsForToken(token string) []string {
	for _, t := range p.tokens {
		if subtle.ConstantTimeCompare([]byte(t.Token), []byte(token)) == 1 {
			return t.Groups
		}
	}
	return nil
}

// Init the provider.
func (p *Provider) Init() error {
	return nil
}

// Provide creates and send dynamic configuration.
func (p *Provider) Provide(cfgChan chan<- json.Marshaler) error {
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel

	// Start local HTTP server (bind to port 0 to get an OS-assigned port)
	err := p.startServer(ctx)
	if err != nil {
		return err
	}

	go func() {
		defer func() {
			if err := recover(); err != nil {
				log.Print(err)
			}
		}()

		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()

		for {
			configuration := p.generateConfiguration()
			cfgChan <- &dynamic.JSONPayload{Configuration: configuration}

			select {
			case req := <-p.allowListChan:
				p.grant(req)
				err = p.persistAllowList()
				if err != nil {
					log.Printf("Error persisting allowlist: %v", err)
				}

			case <-ticker.C:
				p.purgeExpiredIps()

			case <-ctx.Done():
				return
			}
		}
	}()

	return nil
}

func (p *Provider) grant(req unlockRequest) {
	if p.allowList[req.ip] == nil {
		p.allowList[req.ip] = map[string]time.Time{}
	}
	expiry := time.Now().Add(p.expiration)
	for _, g := range req.groups {
		p.allowList[req.ip][g] = expiry
	}
}

func (p *Provider) purgeExpiredIps() {
	now := time.Now()
	for ip, groups := range p.allowList {
		for g, expiry := range groups {
			if now.After(expiry) {
				delete(groups, g)
			}
		}
		if len(groups) == 0 {
			delete(p.allowList, ip)
		}
	}
	_ = p.persistAllowList()
}

func (p *Provider) loadAllowList() error {
	data, err := os.ReadFile(p.persistenceFilepath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}

	if len(data) == 0 {
		return nil
	}

	var entries []AllowListEntry
	if err := json.Unmarshal(data, &entries); err != nil {
		return err
	}

	for _, e := range entries {
		// entries without groups (written by older versions) are dropped
		if len(e.Groups) > 0 {
			p.allowList[e.IP] = e.Groups
		}
	}
	return nil
}

func (p *Provider) persistAllowList() error {
	_, _ = os.Stdout.WriteString("Persisting allowlist")
	if p.persistenceFilepath == "" {
		return nil
	}

	entries := make([]AllowListEntry, 0, len(p.allowList))
	for ip, groups := range p.allowList {
		entries = append(entries, AllowListEntry{IP: ip, Groups: groups})
	}

	out, err := json.Marshal(entries)
	if err != nil {
		return err
	}

	return os.WriteFile(p.persistenceFilepath, out, 0o644)
}

func (p *Provider) startServer(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		groups := p.groupsForToken(r.URL.Query().Get("token"))
		if groups == nil {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}

		ip := r.Header.Get("X-Real-IP")
		if ip == "" {
			http.Error(w, "X-Real-IP header not found", http.StatusInternalServerError)
			return
		}

		select {
		case p.allowListChan <- unlockRequest{ip: ip, groups: groups}:
			// do nothing
		case <-ctx.Done():
			// server is about to shut down -> exit immediately
			return
		}

		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		msg := fmt.Sprintf("ip %s added to allowlist for %s", ip, strings.Join(groups, ", "))
		_, _ = w.Write([]byte(msg))
	})
	srv := &http.Server{
		Handler: mux,
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}

	// update serverAddr to the actual address (including assigned port)
	p.serverAddr = ln.Addr().String()
	p.server = srv

	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("server error: %v", err)
		}
	}()

	// shutdown server when context is done
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
	}()

	return nil
}

func (p *Provider) getAllowListSlice(group string) []string {
	now := time.Now()
	// localhost is always allowed, which also keeps the list from being empty
	res := []string{"127.0.0.1"}
	for ip, groups := range p.allowList {
		if ip != "127.0.0.1" && now.Before(groups[group]) {
			res = append(res, ip)
		}
	}
	sort.Strings(res)
	return res
}

// Stop to stop the provider and the related go routines.
func (p *Provider) Stop() error {
	p.cancel()
	return nil
}

func (p *Provider) generateConfiguration() *dynamic.Configuration {
	configuration := &dynamic.Configuration{
		HTTP: &dynamic.HTTPConfiguration{
			Services:    make(map[string]*dynamic.Service),
			Middlewares: make(map[string]*dynamic.Middleware),
		},
		TCP: &dynamic.TCPConfiguration{
			Middlewares: make(map[string]*dynamic.TCPMiddleware),
		},
	}

	// Add an HTTP service that points to the local server
	url := fmt.Sprintf("http://%s", p.serverAddr)
	configuration.HTTP.Services["service"] = &dynamic.Service{
		LoadBalancer: &dynamic.ServersLoadBalancer{
			Servers: []dynamic.Server{{URL: url}},
		},
	}

	for _, group := range p.groups {
		allowList := p.getAllowListSlice(group)
		name := "middleware-" + group

		configuration.HTTP.Middlewares[name] = &dynamic.Middleware{
			IPWhiteList: &dynamic.IPWhiteList{
				SourceRange: allowList,
			},
		}

		configuration.TCP.Middlewares[name] = &dynamic.TCPMiddleware{
			IPWhiteList: &dynamic.TCPIPWhiteList{
				SourceRange: allowList,
			},
		}
	}

	return configuration
}
