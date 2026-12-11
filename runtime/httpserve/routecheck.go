//go:build datapages_routecheck

package httpserve

// routeCheckTag makes every server compare each route the router of
// DATAPAGES_EXPERIMENT=router serves with the route of net/http.ServeMux and
// exit the process on a difference. The acceptance suite builds its cases
// with the tag.
const routeCheckTag = true
