package cat.hichamlaaouni.dango;

import org.junit.Test;
import static org.junit.Assert.*;

public class AppNavigationTest {
    @Test public void acceptsOnlyConfiguredOriginIncludingDefaultPorts() {
        assertTrue(AppNavigation.sameOrigin("https://dango.example/", "https://DANGO.example:443/login.html"));
        assertTrue(AppNavigation.sameOrigin("http://dango.local:8787/", "http://dango.local:8787/#settings"));
        assertFalse(AppNavigation.sameOrigin("https://dango.example/", "http://dango.example/"));
        assertFalse(AppNavigation.sameOrigin("https://dango.example/", "https://dango.example:8443/"));
        assertFalse(AppNavigation.sameOrigin("https://dango.example/", "https://dango.example.attacker.invalid/"));
        assertFalse(AppNavigation.sameOrigin("https://dango.example/", "https://user@dango.example/"));
        assertFalse(AppNavigation.sameOrigin("https://dango.example/", "about:blank"));
        assertFalse(AppNavigation.sameOrigin("https://dango.example/", null));
    }
}
