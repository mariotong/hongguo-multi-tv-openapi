//go:build windows

package media

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// The Store's public download service (FE3), the one the Store app and
// Windows Update use. It answers without an account: the catalog names a
// product's packages, SyncUpdates lists their files, and
// GetExtendedUpdateInfo2 signs a download address on Microsoft's CDN. Its
// certificate chains to Microsoft Root Certificate Authority 2011, which
// every Windows trusts.
const (
	storeCatalogURL = "https://displaycatalog.mp.microsoft.com/v7.0/products/%s?market=US&languages=en-US,neutral&fieldsTemplate=Details"
	fe3URL          = "https://fe3.delivery.mp.microsoft.com/ClientWebService/client.asmx"
	fe3SecuredURL   = fe3URL + "/secured"
	fe3NS           = `xmlns="http://www.microsoft.com/SoftwareDistribution/Server/ClientWebService"`
	// What the Store sends for an x64 Windows 11 22H2 client (2026-12-01,
	// tested); the newest package this OS can run is picked from the catalog.
	fe3DeviceAttributes = "E:BranchReadinessLevel=CBB&amp;CurrentBranch=ni_release&amp;FlightRing=Retail&amp;AttrDataVer=177&amp;InstallLanguage=en-US&amp;OSUILocale=en-US&amp;InstallationType=Client&amp;OSArchitecture=AMD64&amp;IsRetailOS=1&amp;OSVersion=10.0.22621.1&amp;App=WU_STORE&amp;AppVer=10.0.22621.1&amp;TelemetryLevel=1"
	fe3InstalledIDs     = "1,2,3,11,19,544,549,2359974,2359977,5169044,8788830,23110993,23110994,54341900,54343656,59830006,59830007,59830008,60484010,62450018,62450019,62450020,66027979,66053150,97657898,98822896,98959022,98959023,98959024,98959025,98959026,104433538,104900364,105489019,117765322,129905029,130040031,132387090,132393049,133399034,138537048,140377312,143747671,158941041,158941042,158941043,158941044,159123858,159130928,164836897,164847386,164848327,164852241,164852246,164852252,164852253"
)

// storeFile is one package file on Microsoft's CDN.
type storeFile struct {
	Name string // the package full name, e.g. Microsoft.HEVCVideoExtension_2.4.149.0_neutral_~_8wekyb3d8bbwe
	URL  string
	SHA1 string // base64, as FE3 states it
	Size int64
}

// storeCatalogPackage is one package of a product, with the oldest Windows
// build it installs on.
type storeCatalogPackage struct {
	FullName string
	MinBuild uint16
}

// resolveStorePackage finds the newest package of a free Store product that
// installs on Windows build osBuild, and its download address.
func resolveStorePackage(ctx context.Context, client *http.Client, productID string, osBuild uint16) (storeFile, error) {
	category, pkgs, err := storeCatalog(ctx, client, productID)
	if err != nil {
		return storeFile{}, err
	}
	files, err := fe3Files(ctx, client, category)
	if err != nil {
		return storeFile{}, err
	}
	for _, p := range pkgs {
		if p.MinBuild > osBuild {
			continue
		}
		f, ok := files[p.FullName]
		if !ok {
			continue
		}
		f.URL, err = fe3FileURL(ctx, client, f.updateID, f.revision, f.SHA1)
		if err != nil {
			return storeFile{}, err
		}
		return f.storeFile, nil
	}
	return storeFile{}, fmt.Errorf("media: no package of %s installs on Windows build %d", productID, osBuild)
}

// storeCatalog reads a product's update category and its packages, newest
// first.
func storeCatalog(ctx context.Context, client *http.Client, productID string) (string, []storeCatalogPackage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf(storeCatalogURL, productID), nil)
	if err != nil {
		return "", nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", nil, fmt.Errorf("media: Store catalog: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", nil, fmt.Errorf("media: Store catalog: HTTP %d", resp.StatusCode)
	}
	var doc struct {
		Product struct {
			DisplaySkuAvailabilities []struct {
				Sku struct {
					Properties struct {
						FulfillmentData struct{ WuCategoryId string }
						Packages        []struct {
							PackageFullName      string
							PlatformDependencies []struct {
								PlatformName string
								MinVersion   uint64
							}
						}
					}
				}
			}
		}
	}
	if err := json.NewDecoder(resp.Body).Decode(&doc); err != nil {
		return "", nil, fmt.Errorf("media: Store catalog: %w", err)
	}
	for _, s := range doc.Product.DisplaySkuAvailabilities {
		props := s.Sku.Properties
		if props.FulfillmentData.WuCategoryId == "" {
			continue
		}
		var pkgs []storeCatalogPackage
		for _, p := range props.Packages {
			min := uint16(0)
			for _, d := range p.PlatformDependencies {
				if d.PlatformName == "Windows.Universal" || d.PlatformName == "Windows.Desktop" {
					min = uint16(d.MinVersion >> 16) // major.minor.build.revision, 16 bits each
				}
			}
			pkgs = append(pkgs, storeCatalogPackage{FullName: p.PackageFullName, MinBuild: min})
		}
		sort.SliceStable(pkgs, func(i, j int) bool {
			return packageVersion(pkgs[i].FullName) > packageVersion(pkgs[j].FullName)
		})
		return props.FulfillmentData.WuCategoryId, pkgs, nil
	}
	return "", nil, fmt.Errorf("media: Store catalog has no download for %s", productID)
}

// packageVersion packs the version in a package full name for ordering.
func packageVersion(fullName string) uint64 {
	parts := strings.Split(fullName, "_")
	if len(parts) < 2 {
		return 0
	}
	var v uint64
	for _, n := range strings.SplitN(parts[1], ".", 4) {
		x, _ := strconv.ParseUint(n, 10, 16)
		v = v<<16 | x
	}
	return v
}

type fe3File struct {
	storeFile
	updateID string
	revision string
}

// fe3Files lists the package files of an update category by package full name.
func fe3Files(ctx context.Context, client *http.Client, category string) (map[string]fe3File, error) {
	var cookie struct {
		Data string `xml:"Body>GetCookieResponse>GetCookieResult>EncryptedData"`
	}
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	if err := fe3Call(ctx, client, fe3URL, "GetCookie", `<GetCookie `+fe3NS+`><oldCookie></oldCookie><lastChange>2015-10-21T17:01:07.1472913Z</lastChange><currentTime>`+now+`</currentTime><protocolVersion>1.40</protocolVersion></GetCookie>`, &cookie); err != nil {
		return nil, err
	}
	if cookie.Data == "" {
		return nil, errors.New("media: FE3 sent no cookie")
	}
	var ids strings.Builder
	for _, id := range strings.Split(fe3InstalledIDs, ",") {
		ids.WriteString("<int>" + id + "</int>")
	}
	body := `<SyncUpdates ` + fe3NS + `><cookie><Expiration>2045-03-11T02:02:48Z</Expiration><EncryptedData>` + cookie.Data + `</EncryptedData></cookie><parameters><ExpressQuery>false</ExpressQuery><InstalledNonLeafUpdateIDs>` + ids.String() + `</InstalledNonLeafUpdateIDs><SkipSoftwareSync>false</SkipSoftwareSync><NeedTwoGroupOutOfScopeUpdates>true</NeedTwoGroupOutOfScopeUpdates><FilterAppCategoryIds><CategoryIdentifier><Id>` + category + `</Id></CategoryIdentifier></FilterAppCategoryIds><TreatAppCategoryIdsAsInstalled>true</TreatAppCategoryIdsAsInstalled><AlsoPerformRegularSync>false</AlsoPerformRegularSync><ComputerSpec/><ExtendedUpdateInfoParameters><XmlUpdateFragmentTypes><XmlUpdateFragmentType>Extended</XmlUpdateFragmentType></XmlUpdateFragmentTypes><Locales><string>en-US</string><string>en</string></Locales></ExtendedUpdateInfoParameters><ClientPreferredLanguages><string>en-US</string></ClientPreferredLanguages><ProductsParameters><SyncCurrentVersionOnly>false</SyncCurrentVersionOnly><DeviceAttributes>` + fe3DeviceAttributes + `</DeviceAttributes><CallerAttributes>Interactive=1;IsSeeker=0;</CallerAttributes><Products/></ProductsParameters></parameters></SyncUpdates>`
	type update struct {
		ID  string `xml:"ID"`
		XML string `xml:"Xml"`
	}
	var sync struct {
		New      []update `xml:"Body>SyncUpdatesResponse>SyncUpdatesResult>NewUpdates>UpdateInfo"`
		Extended []update `xml:"Body>SyncUpdatesResponse>SyncUpdatesResult>ExtendedUpdateInfo>Updates>Update"`
	}
	if err := fe3Call(ctx, client, fe3URL, "SyncUpdates", body, &sync); err != nil {
		return nil, err
	}
	// NewUpdates carries each update's identity, ExtendedUpdateInfo its
	// files; both are keyed by the same local ID. The first UpdateIdentity
	// is the update's own; later ones name its prerequisites and bundles.
	identity := map[string][2]string{}
	for _, u := range sync.New {
		forEachElement(u.XML, func(name string, attr map[string]string) {
			if _, seen := identity[u.ID]; !seen && name == "UpdateIdentity" {
				identity[u.ID] = [2]string{attr["UpdateID"], attr["RevisionNumber"]}
			}
		})
	}
	files := map[string]fe3File{}
	for _, u := range sync.Extended {
		id, ok := identity[u.ID]
		if !ok {
			continue
		}
		forEachElement(u.XML, func(name string, attr map[string]string) {
			pkg := attr["InstallerSpecificIdentifier"]
			if name != "File" || pkg == "" {
				return
			}
			size, _ := strconv.ParseInt(attr["Size"], 10, 64)
			files[pkg] = fe3File{storeFile: storeFile{Name: pkg, SHA1: attr["Digest"], Size: size}, updateID: id[0], revision: id[1]}
		})
	}
	return files, nil
}

// fe3FileURL asks for the signed CDN address of the file with that digest.
func fe3FileURL(ctx context.Context, client *http.Client, updateID, revision, digest string) (string, error) {
	body := `<GetExtendedUpdateInfo2 ` + fe3NS + `><updateIDs><UpdateIdentity><UpdateID>` + updateID + `</UpdateID><RevisionNumber>` + revision + `</RevisionNumber></UpdateIdentity></updateIDs><infoTypes><XmlUpdateFragmentType>FileUrl</XmlUpdateFragmentType><XmlUpdateFragmentType>FileDecryption</XmlUpdateFragmentType></infoTypes><deviceAttributes>` + fe3DeviceAttributes + `</deviceAttributes></GetExtendedUpdateInfo2>`
	var out struct {
		Files []struct {
			Digest string `xml:"FileDigest"`
			URL    string `xml:"Url"`
		} `xml:"Body>GetExtendedUpdateInfo2Response>GetExtendedUpdateInfo2Result>FileLocations>FileLocation"`
	}
	if err := fe3Call(ctx, client, fe3SecuredURL, "GetExtendedUpdateInfo2", body, &out); err != nil {
		return "", err
	}
	for _, f := range out.Files {
		if f.Digest == digest && f.URL != "" {
			return f.URL, nil
		}
	}
	return "", errors.New("media: FE3 gave no address for the package")
}

func fe3Call(ctx context.Context, client *http.Client, to, action, body string, out any) error {
	var msgID [16]byte
	_, _ = rand.Read(msgID[:])
	now := time.Now().UTC()
	stamp := func(t time.Time) string { return t.Format("2006-01-02T15:04:05.000Z") }
	envelope := `<s:Envelope xmlns:a="http://www.w3.org/2005/08/addressing" xmlns:s="http://www.w3.org/2003/05/soap-envelope"><s:Header>` +
		`<a:Action s:mustUnderstand="1">http://www.microsoft.com/SoftwareDistribution/Server/ClientWebService/` + action + `</a:Action>` +
		fmt.Sprintf(`<a:MessageID>urn:uuid:%x-%x-%x-%x-%x</a:MessageID>`, msgID[0:4], msgID[4:6], msgID[6:8], msgID[8:10], msgID[10:]) +
		`<a:To s:mustUnderstand="1">` + to + `</a:To>` +
		`<o:Security s:mustUnderstand="1" xmlns:o="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-secext-1.0.xsd"><Timestamp xmlns="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd"><Created>` + stamp(now) + `</Created><Expires>` + stamp(now.Add(5*time.Minute)) + `</Expires></Timestamp>` +
		`<wuws:WindowsUpdateTicketsToken wsu:id="ClientMSA" xmlns:wsu="http://docs.oasis-open.org/wss/2004/01/oasis-200401-wss-wssecurity-utility-1.0.xsd" xmlns:wuws="http://schemas.microsoft.com/msus/2014/10/WindowsUpdateAuthorization"><TicketType Name="MSA" Version="1.0" Policy="MBI_SSL"><User/></TicketType></wuws:WindowsUpdateTicketsToken></o:Security>` +
		`</s:Header><s:Body>` + body + `</s:Body></s:Envelope>`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, to, strings.NewReader(envelope))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/soap+xml; charset=utf-8")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("media: FE3 %s: %w", action, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("media: FE3 %s: %w", action, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("media: FE3 %s: HTTP %d", action, resp.StatusCode)
	}
	if err := xml.Unmarshal(data, out); err != nil {
		return fmt.Errorf("media: FE3 %s: %w", action, err)
	}
	return nil
}

// forEachElement walks the start elements of an XML fragment, as FE3 nests
// each update's own XML inside the reply as text.
func forEachElement(fragment string, fn func(name string, attr map[string]string)) {
	d := xml.NewDecoder(strings.NewReader("<r>" + fragment + "</r>"))
	for {
		tok, err := d.Token()
		if err != nil {
			return
		}
		if se, ok := tok.(xml.StartElement); ok {
			attr := make(map[string]string, len(se.Attr))
			for _, a := range se.Attr {
				attr[a.Name.Local] = a.Value
			}
			fn(se.Name.Local, attr)
		}
	}
}

// downloadStoreFile saves f to path, reporting progress (0-100), and checks
// it against the SHA-1 FE3 states.
func downloadStoreFile(ctx context.Context, client *http.Client, f storeFile, path string, progress func(int)) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.URL, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("media: download %s: %w", f.Name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("media: download %s: HTTP %d", f.Name, resp.StatusCode)
	}
	out, err := os.Create(path)
	if err != nil {
		return err
	}
	h := sha1.New()
	var done int64
	buf := make([]byte, 256<<10)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, err := out.Write(buf[:n]); err != nil {
				out.Close()
				return err
			}
			h.Write(buf[:n])
			done += int64(n)
			if progress != nil && f.Size > 0 {
				progress(int(done * 100 / f.Size))
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			out.Close()
			return fmt.Errorf("media: download %s: %w", f.Name, rerr)
		}
	}
	if err := out.Close(); err != nil {
		return err
	}
	want, _ := base64.StdEncoding.DecodeString(f.SHA1)
	if !bytes.Equal(h.Sum(nil), want) {
		return fmt.Errorf("media: download %s: checksum mismatch", f.Name)
	}
	return nil
}
