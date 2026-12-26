"""Made-up sample data for the mocks. Addresses are from documentation ranges."""
R = "mikrotik/router-rb5009"
S = R + "/services"
GROUPS = {
    "Devices": ["mikrotik/ap-capxl", R, "mikrotik/switch-crs310", "mikrotik/switch-hex"],
    "Router services": [f"{S}/{n}" for n in (
        "capsman", "cloud", "dhcp/dmz", "dhcp/guest", "dhcp/management", "dhcp/services", "dhcp/storage", "dhcp/trusted",
        "dhcp/untrusted", "dhcp/utils", "dns-server", "firewall", "pppoe-client", "routing", "wireguard/peers", "wireguard/server")],
    "Cloudflare": ["cloudflare/primary", "cloudflare/secondary"],
    "1Password": [f"1password/{n}" for n in (
        "Badoink", "kubernetes-home-ops-mikrotik", "kubernetes-utils-mikrotik", "mikrotik-users", "mikrotik-wireguard-keys")],
}
UNITS = [u for g in GROUPS.values() for u in g]
assert len(UNITS) == 27
KINDS = ["create", "update", "replace", "destroy"]

RUNS = [
    ("Today 14:03", "PR plan", "#192 Move guest Wi-Fi to its own VLAN", "Planned", {"create": 3, "update": 5, "replace": 1, "destroy": 1}, "1m 48s", "run"),
    ("Today 13:41", "PR plan", "#190 Allow the media player to reach the NAS", "Planned", {"create": 1}, "1m 31s", ""),
    ("Today 06:24", "Drift check", "main at c15c54e", "Drifted", {"create": 1, "update": 1}, "1m 29s", ""),
    ("Yesterday 21:10", "Apply", "main at c15c54e", "Applied", {"update": 2}, "3m 12s", ""),
    ("Yesterday 20:52", "Apply", "main at 7be10d2", "Failed", {"update": 2}, "6m 40s", "failed"),
    ("Yesterday 14:24", "Drift check", "main at 41fa9c3", "Clean", {}, "1m 27s", ""),
]

CHANGED = [
    (f"{S}/firewall", {"create": 2, "update": 1, "destroy": 1}, "router-rb5009", """
  # routeros_ip_firewall_filter.rules["guest-to-lan"] will be destroyed
  # (because key ["guest-to-lan"] is not in for_each map)
  - resource "routeros_ip_firewall_filter" "rules" {
      - action        = "accept" -> null
      - chain         = "forward" -> null
      - in_interface  = "bridge" -> null
      - id            = "*1F" -> null
    }

  # routeros_ip_firewall_filter.rules["guest-to-wan"] will be created
  + resource "routeros_ip_firewall_filter" "rules" {
      + action        = "accept"
      + chain         = "forward"
      + in_interface  = "vlan-guest"
      + out_interface = "pppoe-wan"
      + id            = (known after apply)
    }

  # routeros_ip_firewall_filter.rules["guest-dns"] will be created
  + resource "routeros_ip_firewall_filter" "rules" {
      + action        = "accept"
      + chain         = "input"
      + dst_port      = "53"
      + in_interface  = "vlan-guest"
      + protocol      = "udp"
      + id            = (known after apply)
    }

  # routeros_ip_firewall_filter.rules["drop-guest"] will be updated in-place
  ~ resource "routeros_ip_firewall_filter" "rules" {
        id            = "*22"
      ~ in_interface  = "bridge" -> "vlan-guest"
    }

Plan: 2 to add, 1 to change, 1 to destroy.
"""),
    (f"{S}/dhcp/guest", {"update": 1, "replace": 1}, "router-rb5009", """
  # routeros_ip_dhcp_server.this must be replaced
-/+ resource "routeros_ip_dhcp_server" "this" {
      ~ id            = "*4" -> (known after apply)
      ~ interface     = "bridge" -> "vlan-guest" # forces replacement
        name          = "guest"
    }

  # routeros_ip_dhcp_server_network.this will be updated in-place
  ~ resource "routeros_ip_dhcp_server_network" "this" {
        id            = "*4"
      ~ gateway       = "192.0.2.1" -> "198.51.100.1"
    }

Plan: 1 to add, 1 to change, 1 to destroy.
"""),
    (R, {"create": 1}, "", """
  # routeros_interface_vlan.this["guest"] will be created
  + resource "routeros_interface_vlan" "this" {
      + interface     = "bridge"
      + name          = "vlan-guest"
      + vlan_id       = 42
      + id            = (known after apply)
    }

Plan: 1 to add, 0 to change, 0 to destroy.
"""),
    (f"{S}/capsman", {"update": 2}, "router-rb5009", """
  # routeros_wifi_datapath.this["guest"] will be updated in-place
  ~ resource "routeros_wifi_datapath" "this" {
        id            = "*3"
      ~ vlan_id       = "1" -> "42"
    }

  # routeros_wifi_security.this["guest"] will be updated in-place
  ~ resource "routeros_wifi_security" "this" {
        id            = "*3"
      ~ passphrase    = (sensitive value)
    }

Plan: 0 to add, 2 to change, 0 to destroy.
"""),
    ("1password/Badoink", {"update": 1}, "capsman", """
  # onepassword_item.this will be updated in-place
  ~ resource "onepassword_item" "this" {
        id            = "vaults/example/items/example"
      ~ password      = (sensitive value)
    }

Plan: 0 to add, 1 to change, 0 to destroy.
"""),
]
assert {k: sum(c.get(k, 0) for _, c, *_ in CHANGED) for k in KINDS} == RUNS[0][4]
