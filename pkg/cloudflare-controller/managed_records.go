package cloudflarecontroller

import (
	"context"
	"strings"

	"github.com/cfgwdev/cloudflared-gateway-api/pkg/exposure"
	"github.com/cfgwdev/cloudflared-gateway-api/pkg/metrics"
	"github.com/cloudflare/cloudflare-go"
	"github.com/go-logr/logr"
	"github.com/pkg/errors"
)

// ManagedHostnames returns every hostname this controller holds an ownership TXT
// record for, mapped to the tunnel named in that record. It reads the accounts'
// zones, so it is what a periodic sweep uses to find leftovers whose owning
// Kubernetes object is gone.
func ManagedHostnames(ctx context.Context, logger logr.Logger, cfClient *cloudflare.API) (map[string]string, error) {
	zones, err := cfClient.ListZones(ctx)
	if err != nil {
		metrics.CloudflareAPIErrors.WithLabelValues("list_zones").Inc()
		return nil, errors.Wrap(err, "list cloudflare zones")
	}

	hostnames := make(map[string]string)
	for _, zone := range zones {
		records, _, err := cfClient.ListDNSRecords(ctx, cloudflare.ResourceIdentifier(zone.ID), cloudflare.ListDNSRecordsParams{
			Type: "TXT",
		})
		if err != nil {
			metrics.CloudflareAPIErrors.WithLabelValues("list_dns_records").Inc()
			return nil, errors.Wrapf(err, "list TXT records for zone %s", zone.Name)
		}

		for _, record := range records {
			if !strings.HasPrefix(record.Name, ManagedRecordTXTPrefix+".") {
				continue
			}
			content, err := parseTXTContent(record.Content)
			if err != nil || content.Controller != ControllerIdentifier {
				logger.V(1).Info("skipping ownership TXT record with unreadable content", "name", record.Name)
				continue
			}
			hostnames[hostnameFromTXTName(record.Name)] = content.Tunnel
		}
	}
	return hostnames, nil
}

// DeleteManagedRecords removes the ownership TXT record of every hostname and,
// when it still points at a Cloudflare tunnel, its CNAME. Ownership is proven by
// the TXT record this controller wrote, so a record repointed by someone else
// keeps its CNAME. Hostnames outside the account's zones are skipped.
func DeleteManagedRecords(ctx context.Context, logger logr.Logger, cfClient *cloudflare.API, hostnames []string) error {
	if len(hostnames) == 0 {
		return nil
	}

	zones, err := cfClient.ListZones(ctx)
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
			logger.V(1).Info("hostname is not in a managed zone, nothing to delete", "hostname", hostname)
			continue
		}
		hostnamesByZone[zone] = append(hostnamesByZone[zone], hostname)
	}

	for zoneName, names := range hostnamesByZone {
		ok, zone := findZoneByName(zoneName, zones)
		if !ok {
			return errors.Errorf("zone %s not found", zoneName)
		}
		if err := deleteManagedRecordsForZone(ctx, logger, cfClient, names, zone); err != nil {
			return errors.Wrapf(err, "delete managed records for zone %s", zoneName)
		}
	}
	return nil
}

func deleteManagedRecordsForZone(ctx context.Context, logger logr.Logger, cfClient *cloudflare.API, hostnames []string, zone cloudflare.Zone) error {
	cnameRecords, _, err := cfClient.ListDNSRecords(ctx, cloudflare.ResourceIdentifier(zone.ID), cloudflare.ListDNSRecordsParams{Type: "CNAME"})
	if err != nil {
		metrics.CloudflareAPIErrors.WithLabelValues("list_dns_records").Inc()
		return errors.Wrapf(err, "list CNAME records for zone %s", zone.Name)
	}
	txtRecords, _, err := cfClient.ListDNSRecords(ctx, cloudflare.ResourceIdentifier(zone.ID), cloudflare.ListDNSRecordsParams{Type: "TXT"})
	if err != nil {
		metrics.CloudflareAPIErrors.WithLabelValues("list_dns_records").Inc()
		return errors.Wrapf(err, "list TXT records for zone %s", zone.Name)
	}

	for _, hostname := range hostnames {
		for _, record := range cnameRecords {
			if record.Name != hostname || !strings.HasSuffix(record.Content, ".cfargotunnel.com") {
				continue
			}
			if err := cfClient.DeleteDNSRecord(ctx, cloudflare.ResourceIdentifier(zone.ID), record.ID); err != nil {
				metrics.CloudflareAPIErrors.WithLabelValues("delete_dns_record").Inc()
				return errors.Wrapf(err, "delete CNAME record %s", record.Name)
			}
			metrics.DNSRecordOperations.WithLabelValues("delete", "CNAME").Inc()
			logger.Info("deleted orphaned CNAME record", "hostname", record.Name)
		}

		txtName := managedTXTRecordName(hostname)
		for _, record := range txtRecords {
			if record.Name != txtName {
				continue
			}
			if err := cfClient.DeleteDNSRecord(ctx, cloudflare.ResourceIdentifier(zone.ID), record.ID); err != nil {
				metrics.CloudflareAPIErrors.WithLabelValues("delete_dns_record").Inc()
				return errors.Wrapf(err, "delete TXT record %s", record.Name)
			}
			metrics.DNSRecordOperations.WithLabelValues("delete", "TXT").Inc()
			logger.Info("deleted orphaned ownership TXT record", "hostname", record.Name)
		}
	}
	return nil
}

// hostnameFromTXTName reverses managedTXTRecordName.
func hostnameFromTXTName(txtName string) string {
	return strings.TrimPrefix(txtName, ManagedRecordTXTPrefix+".")
}
