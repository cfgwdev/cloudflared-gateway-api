package cloudflarecontroller

import (
	"bytes"
	"context"
	"reflect"
	"slices"
	"strings"
	"text/template"
	"time"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/exposure"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/metrics"
	"github.com/cloudflare/cloudflare-go"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
)

type TunnelClientInterface interface {
	PutExposures(ctx context.Context, exposures []exposure.Exposure) error
	TunnelDomain() string
	FetchTunnelToken(ctx context.Context) (string, error)
}

var _ TunnelClientInterface = &TunnelClient{}

type TunnelClient struct {
	logger             logr.Logger
	cfClient           *cloudflare.API
	accountId          string
	tunnelId           string
	tunnelName         string
	dnsCommentTemplate *template.Template // nil if disabled (empty template string)
}

// DNSCommentTemplateData contains the variables available in the DNS comment template.
// See https://developers.cloudflare.com/dns/manage-dns-records/reference/record-attributes/
// for comment length limits per Cloudflare plan (Free: 100, Pro/Business/Enterprise: 500 chars).
type DNSCommentTemplateData struct {
	TunnelName string // Name of the Cloudflare Tunnel
	TunnelId   string // ID of the Cloudflare Tunnel
	Hostname   string // DNS record hostname (e.g. "app.example.com")
}

func NewTunnelClient(logger logr.Logger, cfClient *cloudflare.API, accountId string, tunnelId string, tunnelName string, dnsCommentTemplate string) *TunnelClient {
	tc := &TunnelClient{
		logger:     logger,
		cfClient:   cfClient,
		accountId:  accountId,
		tunnelId:   tunnelId,
		tunnelName: tunnelName,
	}
	if dnsCommentTemplate != "" {
		tmpl, err := template.New("dns-comment").Parse(dnsCommentTemplate)
		if err != nil {
			logger.Error(err, "failed to parse dns-comment-template, DNS comments will be disabled", "template", dnsCommentTemplate)
		} else {
			tc.dnsCommentTemplate = tmpl
		}
	}
	return tc
}

// renderDNSComment renders the DNS comment for a given hostname using the configured template.
// Returns empty string if the template is disabled or rendering fails.
func (t *TunnelClient) renderDNSComment(hostname string) string {
	if t.dnsCommentTemplate == nil {
		return ""
	}
	data := DNSCommentTemplateData{
		TunnelName: t.tunnelName,
		TunnelId:   t.tunnelId,
		Hostname:   hostname,
	}
	var buf bytes.Buffer
	if err := t.dnsCommentTemplate.Execute(&buf, data); err != nil {
		t.logger.Error(err, "failed to render dns comment template", "hostname", hostname)
		return ""
	}
	comment := buf.String()

	// Warn about comment length.
	// Cloudflare enforces per-plan limits: Free=100, Pro/Business/Enterprise=500 chars.
	// See https://developers.cloudflare.com/dns/manage-dns-records/reference/record-attributes/
	if len(comment) > 100 {
		t.logger.Info("rendered DNS comment exceeds 100 characters (Cloudflare Free plan limit, Pro/Business/Enterprise allow 500)",
			"hostname", hostname, "commentLength", len(comment),
		)
	}
	return comment
}

func (t *TunnelClient) PutExposures(ctx context.Context, exposures []exposure.Exposure) error {
	err := t.updateTunnelIngressRules(ctx, exposures)
	if err != nil {
		return errors.Wrap(err, "update tunnel ingress rules")
	}

	err = t.updateDNSCNAMERecord(ctx, exposures)
	if err != nil {
		return errors.Wrap(err, "update DNS CNAME record")
	}

	metrics.ManagedExposures.Set(float64(len(exposure.Active(exposures))))
	metrics.LastSuccessfulSyncTimestamp.Set(float64(time.Now().Unix()))
	return nil
}

func (t *TunnelClient) TunnelDomain() string {
	return tunnelDomain(t.tunnelId)
}

func (t *TunnelClient) updateTunnelIngressRules(ctx context.Context, exposures []exposure.Exposure) error {
	var ingressRules []cloudflare.UnvalidatedIngressRule

	effectiveExposures := exposure.Active(exposures)

	for _, item := range effectiveExposures {
		ingress, err := fromExposureToCloudflareIngress(ctx, item)
		if err != nil {
			return errors.Wrapf(err, "transform to cloudflare ingress")
		}
		ingressRules = append(ingressRules, *ingress)
	}

	// sort the rules: non-wildcard hostnames before wildcard hostnames (wildcards are fallbacks),
	// then alphabetically by hostname, then by path length in descending order
	// to ensure "precedence will be given first to the longest matching path".
	slices.SortFunc(ingressRules, sortIngressRules)

	// at last, append a default 404 service as default route
	ingressRules = append(ingressRules, cloudflare.UnvalidatedIngressRule{
		Service: "http_status:404",
	})

	t.logger.V(3).Info("update cloudflare tunnel config", "ingress-rules", ingressRules)

	current, err := t.cfClient.GetTunnelConfiguration(ctx, cloudflare.ResourceIdentifier(t.accountId), t.tunnelId)
	if err != nil {
		metrics.CloudflareAPIErrors.WithLabelValues("get_tunnel_configuration").Inc()
		return errors.Wrap(err, "get cloudflare tunnel config")
	}

	if reflect.DeepEqual(current.Config.Ingress, ingressRules) {
		t.logger.Info("cloudflare tunnel config unchanged, skipping update")
		return nil
	}

	_, err = t.cfClient.UpdateTunnelConfiguration(ctx,
		cloudflare.ResourceIdentifier(t.accountId),
		cloudflare.TunnelConfigurationParams{
			TunnelID: t.tunnelId,
			Config: cloudflare.TunnelConfiguration{
				Ingress: ingressRules,
			},
		},
	)

	if err != nil {
		metrics.CloudflareAPIErrors.WithLabelValues("update_tunnel_configuration").Inc()
		return errors.Wrap(err, "update cloudflare tunnel config")
	}
	return nil
}

func (t *TunnelClient) updateDNSCNAMERecord(ctx context.Context, exposures []exposure.Exposure) error {
	t.logger.V(3).Info("list zones")
	zones, err := t.cfClient.ListZones(ctx)
	if err != nil {
		metrics.CloudflareAPIErrors.WithLabelValues("list_zones").Inc()
		return errors.Wrap(err, "list cloudflare zones")
	}

	var zoneNames []string
	for _, zone := range zones {
		zoneNames = append(zoneNames, zone.Name)
	}
	t.logger.V(3).Info("zones", "zones", zoneNames)

	var exposuresByZone = make(map[string][]exposure.Exposure)
	for _, item := range exposures {
		ok, zone := zoneBelongedByExposure(item, zoneNames)
		if ok {
			exposuresByZone[zone] = append(exposuresByZone[zone], item)
		} else if item.DisableDNSManagement {
			// DNS management is delegated externally for this exposure; its hostname
			// may live in a zone not managed by this Cloudflare account, so don't
			// require a zone match and skip it from DNS reconciliation.
			t.logger.V(3).Info("DNS management disabled for exposure, skipping DNS reconciliation", "hostname", item.Hostname)
			continue
		} else {
			return errors.Wrapf(ErrHostnameOutsideManagedZones, "hostname %s does not belong to any zone this account manages", item.Hostname)
		}
	}

	for zoneName, items := range exposuresByZone {
		ok, zone := findZoneByName(zoneName, zones)
		if !ok {
			return errors.Errorf("zone %s not found", zoneName)
		}
		err := t.updateDNSCNAMERecordForZone(ctx, items, zone)
		if err != nil {
			return errors.Wrapf(err, "update DNS CNAME record for zone %s", zoneName)
		}
	}
	return nil
}

func (t *TunnelClient) updateDNSCNAMERecordForZone(ctx context.Context, exposures []exposure.Exposure, zone cloudflare.Zone) error {
	cnameDnsRecords, txtDnsRecords, err := t.listZoneRecords(ctx, zone)
	if err != nil {
		return err
	}

	toCreate, toUpdate, toDelete, conflicts, err := syncDNSRecord(t.logger, exposures, cnameDnsRecords, txtDnsRecords, t.tunnelId, t.tunnelName)
	if err != nil {
		return errors.Wrap(err, "sync DNS records")
	}
	t.logger.V(3).Info("sync DNS records", "to-create", toCreate, "to-update", toUpdate, "to-delete", toDelete)

	for _, item := range toCreate {
		t.logger.Info("create DNS record", "type", item.Type, "hostname", item.Hostname, "content", item.Content)
		params := cloudflare.CreateDNSRecordParams{
			Type:    item.Type,
			Name:    item.Hostname,
			Content: item.Content,
			Proxied: cloudflare.BoolPtr(item.Type == "CNAME"),
			TTL:     1,
		}
		// Add comment to every managed record if template is configured.
		// Comments are informational only; ownership is tracked via TXT record content.
		// See https://developers.cloudflare.com/dns/manage-dns-records/reference/record-attributes/
		if comment := t.renderDNSComment(item.Hostname); comment != "" {
			params.Comment = comment
		}
		_, err := t.cfClient.CreateDNSRecord(ctx, cloudflare.ResourceIdentifier(zone.ID), params)
		if err != nil {
			metrics.CloudflareAPIErrors.WithLabelValues("create_dns_record").Inc()
			return errors.Wrapf(err, "create DNS record for zone %s, hostname %s", zone.Name, item.Hostname)
		}
		metrics.DNSRecordOperations.WithLabelValues("create", item.Type).Inc()
	}

	for _, item := range toUpdate {
		t.logger.Info("update DNS record", "id", item.OldRecord.ID, "type", item.Type, "hostname", item.OldRecord.Name, "content", item.Content)
		params := cloudflare.UpdateDNSRecordParams{
			ID:      item.OldRecord.ID,
			Type:    item.Type,
			Name:    item.OldRecord.Name,
			Content: item.Content,
			Proxied: cloudflare.BoolPtr(item.Type == "CNAME"),
			TTL:     1,
		}
		// Add comment to every managed record if template is configured.
		if comment := t.renderDNSComment(item.OldRecord.Name); comment != "" {
			params.Comment = &comment
		}
		_, err := t.cfClient.UpdateDNSRecord(ctx, cloudflare.ResourceIdentifier(zone.ID), params)
		if err != nil {
			metrics.CloudflareAPIErrors.WithLabelValues("update_dns_record").Inc()
			return errors.Wrapf(err, "update DNS record for zone %s, hostname %s", zone.Name, item.OldRecord.Name)
		}
		metrics.DNSRecordOperations.WithLabelValues("update", item.Type).Inc()
	}

	if len(conflicts) > 0 {
		return &HostnameConflictError{Hostnames: conflicts}
	}

	// Migrate legacy comment-based records (separate from normal sync)
	legacyDeletes, err := migrateLegacyDNSRecords(t.logger, exposures, cnameDnsRecords, txtDnsRecords, t.tunnelName)
	if err != nil {
		return errors.Wrap(err, "migrate legacy DNS records")
	}
	toDelete = append(toDelete, legacyDeletes...)

	for _, item := range toDelete {
		t.logger.Info("delete DNS record", "id", item.OldRecord.ID, "type", item.OldRecord.Type, "hostname", item.OldRecord.Name, "content", item.OldRecord.Content)
		err := t.cfClient.DeleteDNSRecord(ctx, cloudflare.ResourceIdentifier(zone.ID), item.OldRecord.ID)
		if err != nil {
			metrics.CloudflareAPIErrors.WithLabelValues("delete_dns_record").Inc()
			return errors.Wrapf(err, "delete DNS record for zone %s, hostname %s", zone.Name, item.OldRecord.Name)
		}
		metrics.DNSRecordOperations.WithLabelValues("delete", item.OldRecord.Type).Inc()
	}

	return nil
}

func zoneBelongedByExposure(exposure exposure.Exposure, zones []string) (bool, string) {
	hostnameDomain := Domain{Name: exposure.Hostname}

	for _, zone := range zones {
		zoneDomain := Domain{Name: zone}
		if hostnameDomain.IsSubDomainOf(zoneDomain) || hostnameDomain.Name == zoneDomain.Name {
			return true, zone
		}
	}
	return false, ""
}

func findZoneByName(zoneName string, zones []cloudflare.Zone) (bool, cloudflare.Zone) {
	for _, zone := range zones {
		if zone.Name == zoneName {
			return true, zone
		}
	}
	return false, cloudflare.Zone{}
}

func (t *TunnelClient) FetchTunnelToken(ctx context.Context) (string, error) {
	return t.cfClient.GetTunnelToken(ctx, cloudflare.ResourceIdentifier(t.accountId), t.tunnelId)
}

// sortIngressRules defines the sort order for Cloudflare tunnel ingress rules:
// non-wildcard hostnames before wildcard hostnames (wildcards act as fallbacks),
// then alphabetically by hostname, then by path length in descending order.
func sortIngressRules(a, b cloudflare.UnvalidatedIngressRule) int {
	aIsWildcard := strings.HasPrefix(a.Hostname, "*.")
	bIsWildcard := strings.HasPrefix(b.Hostname, "*.")
	if aIsWildcard != bIsWildcard {
		if aIsWildcard {
			return 1
		}
		return -1
	}
	// a broader wildcard suffix-matches everything a more specific one
	// covers, so wildcards with more labels must come first:
	// *.internal.example.com before *.example.com
	if aIsWildcard {
		if v := strings.Count(b.Hostname, ".") - strings.Count(a.Hostname, "."); v != 0 {
			return v
		}
	}
	if v := strings.Compare(strings.ToLower(a.Hostname), strings.ToLower(b.Hostname)); v != 0 {
		return v
	}
	if v := len(b.Path) - len(a.Path); v != 0 {
		return v
	}
	// lexical fallback keeps the comparator a total order, the rule list
	// must be deterministic or reconciles would push spurious updates
	return strings.Compare(a.Path, b.Path)
}

// catchAllIngressRules is the whole tunnel configuration of a per-Gateway
// tunnel: every hostname goes to the data-plane proxy. Routing lives in the
// proxy, so route churn never rewrites this.
//
// There is deliberately no trailing `http_status:404` rule. Cloudflare rejects a
// catch-all that is followed by another rule ("Rule #1 is matching the hostname
// ”, but this will match every hostname", error 1056), and the proxy already
// answers 404 for a host it cannot match.
func catchAllIngressRules(proxyTarget string) []cloudflare.UnvalidatedIngressRule {
	return []cloudflare.UnvalidatedIngressRule{
		{Service: proxyTarget},
	}
}

// SetCatchAll points the whole tunnel at proxyTarget. The update is skipped when
// the stored configuration already matches, so repeated reconciles do not thrash
// the Cloudflare API.
func (t *TunnelClient) SetCatchAll(ctx context.Context, proxyTarget string) error {
	rules := catchAllIngressRules(proxyTarget)

	current, err := t.cfClient.GetTunnelConfiguration(ctx, cloudflare.ResourceIdentifier(t.accountId), t.tunnelId)
	if err != nil {
		metrics.CloudflareAPIErrors.WithLabelValues("get_tunnel_configuration").Inc()
		return errors.Wrap(err, "get cloudflare tunnel config")
	}

	if reflect.DeepEqual(current.Config.Ingress, rules) {
		t.logger.Info("cloudflare tunnel config unchanged, skipping update")
		return nil
	}

	_, err = t.cfClient.UpdateTunnelConfiguration(ctx,
		cloudflare.ResourceIdentifier(t.accountId),
		cloudflare.TunnelConfigurationParams{
			TunnelID: t.tunnelId,
			Config: cloudflare.TunnelConfiguration{
				Ingress: rules,
			},
		},
	)
	if err != nil {
		metrics.CloudflareAPIErrors.WithLabelValues("update_tunnel_configuration").Inc()
		return errors.Wrap(err, "update cloudflare tunnel config")
	}
	return nil
}

// SyncDNS creates or updates the proxied record and the ownership TXT record of
// every exposure hostname, and deletes the records of hostnames that are no
// longer exposed.
func (t *TunnelClient) SyncDNS(ctx context.Context, exposures []exposure.Exposure) error {
	if err := t.updateDNSCNAMERecord(ctx, exposures); err != nil {
		return errors.Wrap(err, "update DNS CNAME record")
	}
	metrics.ManagedExposures.Set(float64(len(exposure.Active(exposures))))
	metrics.LastSuccessfulSyncTimestamp.Set(float64(time.Now().Unix()))
	return nil
}

// DeleteDNS removes the records of the given hostnames, but only the ones this
// controller owns: a record counts as owned when its ownership TXT names this
// tunnel. Hostnames in a zone this account does not manage are skipped, and a
// missing record is not an error.
func (t *TunnelClient) DeleteDNS(ctx context.Context, hostnames []string) error {
	if len(hostnames) == 0 {
		return nil
	}

	zones, err := t.cfClient.ListZones(ctx)
	if err != nil {
		metrics.CloudflareAPIErrors.WithLabelValues("list_zones").Inc()
		return errors.Wrap(err, "list cloudflare zones")
	}

	zoneNames := make([]string, 0, len(zones))
	for _, zone := range zones {
		zoneNames = append(zoneNames, zone.Name)
	}

	hostnamesByZone := make(map[string][]string)
	for _, hostname := range hostnames {
		ok, zone := zoneBelongedByExposure(exposure.Exposure{Hostname: hostname}, zoneNames)
		if !ok {
			t.logger.Info("hostname is not in a managed zone, nothing to delete", "hostname", hostname)
			continue
		}
		hostnamesByZone[zone] = append(hostnamesByZone[zone], hostname)
	}

	for zoneName, names := range hostnamesByZone {
		ok, zone := findZoneByName(zoneName, zones)
		if !ok {
			return errors.Errorf("zone %s not found", zoneName)
		}
		if err := t.deleteDNSRecordsForZone(ctx, names, zone); err != nil {
			return errors.Wrapf(err, "delete DNS records for zone %s", zoneName)
		}
	}
	return nil
}

func (t *TunnelClient) deleteDNSRecordsForZone(ctx context.Context, hostnames []string, zone cloudflare.Zone) error {
	cnameRecords, txtRecords, err := t.listZoneRecords(ctx, zone)
	if err != nil {
		return err
	}

	wanted := make(map[string]bool, len(hostnames))
	for _, hostname := range hostnames {
		wanted[hostname] = true
	}

	var ownedCNAMEs []cloudflare.DNSRecord
	for _, record := range cnameRecords {
		if wanted[record.Name] {
			ownedCNAMEs = append(ownedCNAMEs, record)
		}
	}
	var ownedTXTs []cloudflare.DNSRecord
	for _, record := range txtRecords {
		for _, hostname := range hostnames {
			if record.Name == managedTXTRecordName(hostname) {
				ownedTXTs = append(ownedTXTs, record)
			}
		}
	}

	// An empty exposure list turns the tested sync into a pure delete planner:
	// it only proposes deletions for records whose ownership TXT matches this
	// tunnel, which is what keeps a teardown from removing someone else's record.
	_, _, toDelete, _, err := syncDNSRecord(t.logger, nil, ownedCNAMEs, ownedTXTs, t.tunnelId, t.tunnelName)
	if err != nil {
		return errors.Wrap(err, "plan DNS record deletions")
	}

	for _, item := range toDelete {
		t.logger.Info("delete DNS record", "id", item.OldRecord.ID, "type", item.OldRecord.Type, "hostname", item.OldRecord.Name)
		if err := t.cfClient.DeleteDNSRecord(ctx, cloudflare.ResourceIdentifier(zone.ID), item.OldRecord.ID); err != nil {
			metrics.CloudflareAPIErrors.WithLabelValues("delete_dns_record").Inc()
			return errors.Wrapf(err, "delete DNS record for zone %s, hostname %s", zone.Name, item.OldRecord.Name)
		}
		metrics.DNSRecordOperations.WithLabelValues("delete", item.OldRecord.Type).Inc()
	}
	return nil
}

// listZoneRecords returns the CNAME records of zone and the TXT records this
// controller owns, which is the pair every DNS decision is made from.
func (t *TunnelClient) listZoneRecords(ctx context.Context, zone cloudflare.Zone) ([]cloudflare.DNSRecord, []cloudflare.DNSRecord, error) {
	cnameRecords, _, err := t.cfClient.ListDNSRecords(ctx, cloudflare.ResourceIdentifier(zone.ID), cloudflare.ListDNSRecordsParams{
		Type: "CNAME",
	})
	if err != nil {
		metrics.CloudflareAPIErrors.WithLabelValues("list_dns_records").Inc()
		return nil, nil, errors.Wrapf(err, "list CNAME records for zone %s", zone.Name)
	}

	allTXTRecords, _, err := t.cfClient.ListDNSRecords(ctx, cloudflare.ResourceIdentifier(zone.ID), cloudflare.ListDNSRecordsParams{
		Type: "TXT",
	})
	if err != nil {
		metrics.CloudflareAPIErrors.WithLabelValues("list_dns_records").Inc()
		return nil, nil, errors.Wrapf(err, "list TXT records for zone %s", zone.Name)
	}

	var txtRecords []cloudflare.DNSRecord
	for _, record := range allTXTRecords {
		if strings.HasPrefix(record.Name, ManagedRecordTXTPrefix+".") {
			txtRecords = append(txtRecords, record)
		}
	}
	return cnameRecords, txtRecords, nil
}
