/*
Copyright © 2022-2026 SUSE LLC
SPDX-License-Identifier: Apache-2.0

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/
package flock_test

import (
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/deployment"
	"github.com/suse/elemental/v3/pkg/flock"
	"github.com/suse/elemental/v3/pkg/sys"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

func TestFLockSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "SELinux test suite")
}

var _ = Describe("Flock marker", Label("marker"), func() {
	var s *sys.System
	var tfs vfs.FS
	var cleanup func()

	BeforeEach(func() {
		var err error
		tfs, cleanup, err = sysmock.TestFS(nil)
		Expect(err).ToNot(HaveOccurred())

		s, err = sys.NewSystem(sys.WithFS(tfs))
		Expect(err).ToNot(HaveOccurred())
	})

	AfterEach(func() {
		cleanup()
	})

	It("returns no marker if the file does not exist", func() {
		m, err := flock.ReadMarker(s, "/non/existing/path")
		Expect(err).NotTo(HaveOccurred())
		Expect(m).To(BeNil())
	})

	It("is readable while locked and gone after release", func() {
		vols := deployment.RWVolumes{{Path: "/etc", Snapshotted: true}}
		metadata := map[string]any{
			"root":    "/transaction/root",
			"volumes": vols.SnapshottedVolumes(),
		}

		lock, err := flock.AcquireMarker(flock.WithMetadata(metadata), flock.WithSystem(s))
		Expect(err).ToNot(HaveOccurred())

		m, err := flock.ReadMarker(s, lock.Path())
		Expect(err).ToNot(HaveOccurred())
		Expect(m).NotTo(BeNil())
		Expect(m.PID).To(BeNumerically(">", 0))
		Expect(m.Metadata).NotTo(BeNil())
		Expect(m.Metadata["root"]).To(Equal("/transaction/root"))
		// TODO check volumes

		Expect(lock.Release()).To(Succeed())
		Expect(lock.Release()).To(Succeed())

		m, err = flock.ReadMarker(s, lock.Path())
		Expect(err).NotTo(HaveOccurred())
		Expect(m).To(BeNil())
	})

	It("refuses a second concurrent marker", func() {
		lock, err := flock.AcquireMarker(flock.WithSystem(s))
		Expect(err).ToNot(HaveOccurred())
		defer lock.Release()
		_, err = flock.AcquireMarker(flock.WithSystem(s))
		Expect(err).To(MatchError(ContainSubstring("already taken by another process")))
	})
})
