# A NAT network on the libvirt host. The provider serves DHCP on the whole network, so the
# XSLT moves the start of the range past the API and ingress addresses.
resource "libvirt_network" "this" {
  name      = var.cluster_name
  mode      = "nat"
  addresses = [var.network_cidr]
  autostart = true

  dhcp {
    enabled = true
  }

  dns {
    enabled = true
  }

  xml {
    xslt = <<-EOT
      <?xml version="1.0"?>
      <xsl:stylesheet version="1.0" xmlns:xsl="http://www.w3.org/1999/XSL/Transform">
        <xsl:output omit-xml-declaration="yes" indent="yes"/>
        <xsl:template match="node()|@*">
          <xsl:copy><xsl:apply-templates select="node()|@*"/></xsl:copy>
        </xsl:template>
        <xsl:template match="/network/ip/dhcp/range/@start">
          <xsl:attribute name="start">${var.dhcp_start}</xsl:attribute>
        </xsl:template>
      </xsl:stylesheet>
    EOT
  }
}
