package seed

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"strings"
	"time"
	"uuid"

	"koro/internal/orders"
	"koro/internal/platform/testutil/fake"
)

// DoorEmail is the demo door worker (BE-283): an adult verified student of
// the main university with the demo password, scanner staff of the main
// club's upcoming talk.
const DoorEmail = "demo.kapi@example.test"

// PresentationDemo names the rows of the presentation scenarios (BE-283).
type PresentationDemo struct {
	DoorUserID  uuid.UUID // DoorEmail
	DoorEventID uuid.UUID // the event DoorEmail scans tickets of (event_staff role scanner)
	// PendingEduIDs are the pending student documents of the review queue
	// (planned only when Options.QuarantineBucket is set).
	PendingEduIDs []uuid.UUID
	// TransferIDs are the unmatched incoming transfers of the finance
	// screen: the first one carries the reference code of an unpaid order
	// with its exact amount, the second one has no reference.
	TransferIDs []uuid.UUID
}

// Ordinals of the presentation rows: beyond every earlier row of their
// kind, so the rows before them keep their IDs.
const (
	doorUserN     = 3000 // users
	pendingUserN  = 3001 // users 3001, 3002
	doorEduN      = 1000 // edu_verifications
	pendingEduN   = 1001 // edu_verifications 1001, 1002
	pendingDocs   = 2
	demoOrderNo   = "KRDEM00000" // the package order (commerceOrder 0)
	transferRefs  = "DEMO-HAVALE-"
	docName       = "ornek-ogrenci-belgesi.png"
	docMIME       = "image/png"
	docOwner      = "identity" // files.Owner.Module of student documents
	docPurpose    = "edu_document"
	staffRoleDoor = "scanner"
)

// presentation adds the scenarios the presentation walk-through needs
// (BE-283): a door worker of an upcoming event, pending student documents
// (when the documents can be staged) and unmatched incoming transfers.
// It runs after every other step and draws only from the name generator,
// never from the random source the rows before it used: every earlier row
// (IDs, values and order) is unchanged, so a database seeded before BE-283
// gains only these rows on the next run.
func (b *builder) presentation() error {
	if err := b.doorWorker(); err != nil {
		return err
	}
	b.pendingDocuments()
	return b.transfers()
}

// verifiedStudent adds an adult verified student of university k (no
// club, no follow): the account, its document verification and profile.
func (b *builder) verifiedStudent(userN, eduN, k int, email, first, last string, birth time.Time) uuid.UUID {
	u := b.ref.Universities[k]
	id := b.user(userN, email, first, last, "student", &birth)
	verified := b.now.AddDate(0, 0, -60)
	b.p.add("edu_verifications", "id", b.id("edu", eduN), "user_id", id, "method", "document", "university_id", u.ID,
		"status", "verified", "verified_at", verified, "expires_at", verified.AddDate(1, 0, 0), "reviewed_by", b.admin1,
		"review_note", "Demo: sentetik öğrenci belgesi", "created_at", verified, "updated_at", verified)
	s := &student{uni: k, year: 3}
	var dept, degree any = nil, "bachelor"
	if len(u.Departments) > 0 {
		d := u.Departments[0]
		s.dept = &d
		dept, degree = d.ID, cmp.Or(d.DegreeLevel, "bachelor")
	}
	grad := time.Date(b.now.Year()+2, time.June, 1, 0, 0, 0, 0, time.UTC)
	b.p.add("student_profiles", "user_id", id, "university_id", u.ID, "department_id", dept, "degree_level", degree,
		"class_year", s.year, "expected_graduation", date(grad), "status", "active", "city", u.City,
		"completed_sections", []string{"basics"}, "audience_keys", s.audienceKeys(u), "audience_eligible", true,
		"audience_refreshed_at", b.now, "created_at", verified, "updated_at", verified)
	return id
}

// doorWorker: DoorEmail works the door of the main club's public talk
// ("Söyleşi: …", published, check-in on, confirmed tickets) as scanner
// staff, so listMyStaffEvents lists it and getEvent says door_access
// scanner. The main club's admin added it, as addEventStaff would.
func (b *builder) doorWorker() error {
	main := b.clubs[0]
	var e *event
	for _, x := range b.events {
		if x.club == main && x.status == "published" && x.checkin && strings.HasPrefix(x.title, "Söyleşi: ") {
			e = x
			break
		}
	}
	if e == nil {
		return errors.New("seed: the main club has no published talk for the door worker")
	}
	birth := b.day.AddDate(-22, -3, -11)
	id := b.verifiedStudent(doorUserN, doorEduN, main.uni, DoorEmail, b.f.FirstName(), b.f.LastName(), birth)
	b.p.add("event_staff", "event_id", e.id, "user_id", id, "org_id", e.orgID, "role", staffRoleDoor,
		"invited_by", main.admin.id, "created_at", b.now.AddDate(0, 0, -2))
	b.p.Demo.Presentation.DoorUserID, b.p.Demo.Presentation.DoorEventID = id, e.id
	b.p.Accounts = append(b.p.Accounts, Account{Email: DoorEmail,
		Role: "student, door scanner (" + e.title + ", " + main.spec.Name + ")"})
	return nil
}

// documentPlan is the conditional student document setup: each document's
// object goes to the quarantine bucket first (StageDocuments), then its
// files row (active, scan pending: what completeUpload leaves) and the
// pending verification are inserted (Apply). The files module's
// rescan_pending job hands the file to the configured scanner (ClamAV in
// staging) like any upload: the seed never marks a file clean.
type documentPlan struct {
	items  []document
	staged bool
}

type document struct {
	eduID, fileID uuid.UUID
	bucket, key   string
	data          []byte
	file, edu     Row
}

// pendingDocuments adds two unverified adult students of the main
// university, each with a pending student document in the review queue
// (platform staff and the main university's representative see it). They
// are planned only when the quarantine bucket is known.
func (b *builder) pendingDocuments() {
	bucket := b.o.QuarantineBucket
	if bucket == "" {
		return
	}
	u := b.ref.Universities[0]
	at := b.now.Add(-2 * time.Hour)
	dp := &documentPlan{}
	for i := range pendingDocs {
		email := fmt.Sprintf("demo.belge%d@%s", i+1, fake.EmailDomain)
		birth := b.day.AddDate(-(20 + i), -(2 + i), -(5 + i))
		userID := b.user(pendingUserN+i, email, b.f.FirstName(), b.f.LastName(), "student", &birth)
		b.p.Accounts = append(b.p.Accounts, Account{Email: email, Role: "student, pending student document (" + u.Name + ")"})
		eduID, fileID := b.id("edu", pendingEduN+i), b.id("file", i)
		data := placeholderDocument(i)
		sum := sha256.Sum256(data)
		key := fmt.Sprintf("%s/%04d/%02d/%s", docPurpose, at.Year(), int(at.Month()), fileID)
		var f, v Plan
		f.add("files", "id", fileID, "purpose", docPurpose, "owner_user_id", userID, "attached_module", docOwner,
			"attached_entity_id", eduID, "attached_at", at, "bucket", bucket, "storage_key", key, "original_name", docName,
			"declared_mime", docMIME, "detected_mime", docMIME, "size_bytes", int64(len(data)), "sha256", sum[:],
			"status", "active", "scan_status", "pending", "uploaded_by", userID, "created_at", at, "updated_at", at)
		v.add("edu_verifications", "id", eduID, "user_id", userID, "method", "document", "university_id", u.ID,
			"document_file_id", fileID, "status", "pending", "created_at", at, "updated_at", at)
		dp.items = append(dp.items, document{eduID: eduID, fileID: fileID, bucket: bucket, key: key, data: data,
			file: f.Rows[0], edu: v.Rows[0]})
		b.p.Demo.Presentation.PendingEduIDs = append(b.p.Demo.Presentation.PendingEduIDs, eduID)
	}
	b.p.docs = dp
}

// placeholderDocument is a synthetic placeholder image (no text, no
// personal data): a white page with a frame and a header band; i varies
// the band so the two documents differ.
func placeholderDocument(i int) []byte {
	const w, h = 600, 400
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	band := color.RGBA{R: 70, G: 110, B: 170, A: 255}
	if i > 0 {
		band.B = 200
	}
	frame := color.RGBA{R: 160, G: 160, B: 160, A: 255}
	for y := range h {
		for x := range w {
			c := color.RGBA{R: 255, G: 255, B: 255, A: 255}
			switch {
			case x < 4 || y < 4 || x >= w-4 || y >= h-4:
				c = frame
			case y < 70:
				c = band
			case y > 120 && y < 300 && (y-120)%30 < 8 && x > 40 && x < w-40-(y%90):
				c = color.RGBA{R: 210, G: 210, B: 210, A: 255} // "text" lines
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		panic("seed: placeholder document: " + err.Error()) // in-memory encoding of a valid image cannot fail
	}
	return buf.Bytes()
}

// transferPlan is the conditional incoming transfer setup: the transfers
// are recorded on the demo collection account only, once it is approved
// (active or retired); an operator's account never gets demo money.
type transferPlan struct {
	account uuid.UUID
	rows    []Row
}

// transfers adds two unmatched incoming transfers entered by the first
// finance admin today: one carries the package order's reference code
// with its exact payable amount (the match suggestion), the other has no
// reference (to be returned or ignored).
func (b *builder) transfers() error {
	if b.p.collection == nil {
		return errors.New("seed: transfers need the collection account plan")
	}
	payable, err := b.orderPayable(demoOrderNo)
	if err != nil {
		return err
	}
	enteredBy := b.id("user", 3) // FinanceEmail1
	at := b.now.Add(-30 * time.Minute)
	tp := &transferPlan{account: b.p.collection.id}
	var p Plan
	for i, t := range []struct {
		amount      int64
		sender, txt string
	}{
		{payable, "ÖRNEK Demo Yazılım A.Ş.", demoOrderNo + " ÖRNEK hedefli gönderi paketi ödemesi"},
		{5000, "ÖRNEK Gönderen", "ÖRNEK açıklamasız havale"},
	} {
		id := b.id("transfer", i)
		var ref any
		if code, ok := orders.ExtractReference(t.txt); ok {
			ref = code
		}
		p.add("incoming_bank_transfers", "id", id, "collection_account_id", tp.account, "value_date", date(b.now.In(istanbul)),
			"amount", t.amount, "currency", "TRY", "sender_name", t.sender, "description", t.txt,
			"bank_reference", fmt.Sprintf("%s%04d", transferRefs, i+1), "extracted_order_no", ref, "status", "unmatched",
			"entry_method", "manual", "entered_by", enteredBy, "created_at", at, "updated_at", at)
		b.p.Demo.Presentation.TransferIDs = append(b.p.Demo.Presentation.TransferIDs, id)
	}
	tp.rows = p.Rows
	b.p.transfers = tp
	return nil
}

// orderPayable is the payable amount of the planned order orderNo.
func (b *builder) orderPayable(orderNo string) (int64, error) {
	for _, r := range b.p.Rows {
		if r.Table != "orders" {
			continue
		}
		var no string
		var payable int64
		for i, c := range r.Cols {
			switch c {
			case "order_no":
				no, _ = r.Vals[i].(string)
			case "payable_amount":
				payable, _ = r.Vals[i].(int64)
			}
		}
		if no == orderNo && payable > 0 {
			return payable, nil
		}
	}
	return 0, fmt.Errorf("seed: no planned order %s", orderNo)
}
