package cat.hichamlaaouni.dango;

import java.net.URI;

final class AppNavigation {
    static boolean sameOrigin(String base, String candidate) {
        if (base == null || candidate == null) return false;
        try {
            URI expected = URI.create(base);
            URI actual = URI.create(candidate);
            return ("http".equalsIgnoreCase(expected.getScheme()) || "https".equalsIgnoreCase(expected.getScheme()))
                    && expected.getScheme().equalsIgnoreCase(actual.getScheme())
                    && expected.getHost() != null && expected.getHost().equalsIgnoreCase(actual.getHost())
                    && actual.getUserInfo() == null && port(expected) == port(actual);
        } catch (IllegalArgumentException exception) {
            return false;
        }
    }

    private static int port(URI uri) {
        return uri.getPort() != -1 ? uri.getPort() : "https".equalsIgnoreCase(uri.getScheme()) ? 443 : 80;
    }
}
