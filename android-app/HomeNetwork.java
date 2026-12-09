package local.torrserver.sd;

import android.content.Context;
import android.net.ConnectivityManager;
import android.net.LinkAddress;
import android.net.LinkProperties;
import android.net.Network;
import android.net.NetworkCapabilities;
import java.io.IOException;
import java.net.Inet4Address;
import java.net.InetAddress;

final class HomeNetwork {
    final String ip;
    final String subnet;

    private HomeNetwork(String ip, int prefixLength) {
        this.ip = ip;
        this.subnet = ip + "/" + prefixLength;
    }

    static HomeNetwork find(Context context) throws IOException {
        ConnectivityManager manager = context.getSystemService(ConnectivityManager.class);
        Network active = manager.getActiveNetwork();
        if (active != null) {
            NetworkCapabilities capabilities = manager.getNetworkCapabilities(active);
            LinkProperties properties = manager.getLinkProperties(active);
            if (capabilities != null && properties != null &&
                    !capabilities.hasTransport(NetworkCapabilities.TRANSPORT_VPN) &&
                    (capabilities.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) ||
                     capabilities.hasTransport(NetworkCapabilities.TRANSPORT_WIFI))) {
                for (LinkAddress link : properties.getLinkAddresses()) {
                    InetAddress address = link.getAddress();
                    if (address instanceof Inet4Address && address.isSiteLocalAddress()) {
                        return new HomeNetwork(address.getHostAddress(), link.getPrefixLength());
                    }
                }
            }
        }
        throw new IOException("Подключи приставку к домашней Wi-Fi или Ethernet сети с IPv4");
    }
}
